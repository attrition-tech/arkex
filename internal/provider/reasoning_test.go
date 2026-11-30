package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/fantasy/providers/openai"
	"charm.land/fantasy/providers/openaicompat"
	"github.com/attrition-tech/arkex/internal/config"
)

func TestReasoningControls(t *testing.T) {
	ref := config.ModelRef{Conn: config.Connection{BaseURL: "https://custom.example/v1"}, Model: config.Model{ID: "custom-model"}}
	if got, _, _ := ReasoningControls(ref); len(got) != 0 {
		t.Fatalf("unknown model advertised controls: %v", got)
	}
	ref.Model.ReasoningLevels, ref.Model.ReasoningDefault = []string{"low", "high"}, "low"
	got, def, _ := ReasoningControls(ref)
	if !reflect.DeepEqual(got, []string{"low", "high"}) || def != "low" {
		t.Fatal("configured capabilities were ignored")
	}
	ref.Model.ReasoningChecked = true
	if _, _, source := ReasoningControls(ref); !strings.Contains(source, "accepted by server") {
		t.Fatal("request acceptance was presented as catalog discovery")
	}
}

func TestSetThinkingResponses(t *testing.T) {
	p, err := openai.New(openai.WithAPIKey("test"), openai.WithUseResponsesAPI())
	if err != nil {
		t.Fatal(err)
	}
	lm, err := p.LanguageModel(t.Context(), "subscription-model")
	if err != nil {
		t.Fatal(err)
	}
	m := &Model{LM: lm, Ref: config.ModelRef{Conn: config.Connection{Kind: config.KindSubscription, Subscription: "chatgpt"}, Model: config.Model{ID: "subscription-model", ReasoningLevels: []string{"low", "high", "xhigh"}}}}
	if err := m.SetThinking("xhigh"); err != nil {
		t.Fatal(err)
	}
	po := m.Opts[lm.Provider()].(*openai.ResponsesProviderOptions)
	if po.ReasoningEffort == nil || *po.ReasoningEffort != "xhigh" || po.ReasoningSummary == nil || *po.ReasoningSummary != "auto" || po.Store == nil || *po.Store {
		t.Fatal("wrong subscription payload")
	}
	if err := m.SetThinking("off"); err == nil || m.Ref.Thinking != "xhigh" {
		t.Fatal("unsupported off changed current selection")
	}
	if err := m.SetThinking(""); err != nil {
		t.Fatal(err)
	}
	if m.Opts[lm.Provider()].(*openai.ResponsesProviderOptions).ReasoningEffort != nil {
		t.Fatal("Default did not remove effort")
	}
	m.Ref.Model.ReasoningLevels = []string{"off", "low", "high"}
	if err := m.SetThinking("off"); err != nil {
		t.Fatal(err)
	}
	if *m.Opts[lm.Provider()].(*openai.ResponsesProviderOptions).ReasoningEffort != "none" {
		t.Fatal("off must become none")
	}
}

func TestSetThinkingToggle(t *testing.T) {
	for _, preset := range []config.Thinking{config.ThinkingDeepSeek, config.ThinkingQwen, config.ThinkingQwenChatTemplate} {
		ref := config.ModelRef{ConnID: "local", Conn: config.Connection{API: config.APIOpenAICompat, BaseURL: "http://localhost:1/v1", Compat: config.Compat{Thinking: preset}}, Model: config.Model{ID: "custom"}}
		m, err := Open(t.Context(), ref, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, level := range []string{"on", "off", ""} {
			if err := m.SetThinking(level); err != nil {
				t.Fatal(err)
			}
			po := m.Opts[m.LM.Provider()].(*openaicompat.ProviderOptions)
			if po.ReasoningEffort != nil {
				t.Fatalf("toggle sent invalid numeric effort: %v", po.ReasoningEffort)
			}
			if level == "" {
				if len(po.ExtraBody) != 0 {
					t.Fatal("default kept toggle")
				}
				continue
			}
			enabled := level == "on"
			switch preset {
			case config.ThinkingDeepSeek:
				want := "disabled"
				if enabled {
					want = "enabled"
				}
				if po.ExtraBody["thinking"].(map[string]any)["type"] != want {
					t.Fatal("wrong DeepSeek toggle")
				}
			case config.ThinkingQwen:
				if po.ExtraBody["enable_thinking"] != enabled {
					t.Fatal("wrong Qwen toggle")
				}
			case config.ThinkingQwenChatTemplate:
				if po.ExtraBody["chat_template_kwargs"].(map[string]any)["enable_thinking"] != enabled {
					t.Fatal("wrong template toggle")
				}
			}
		}
		if err := m.SetThinking("high"); err == nil {
			t.Fatal("toggle-only model accepted effort")
		}
		m.Ref.Model.ReasoningRefreshAfter = time.Now().Add(15 * time.Minute).Unix()
		if err := m.SetThinking("on"); err != nil {
			t.Fatal("a discovery failure removed configured toggle controls", err)
		}
	}
}

func checkReply(w http.ResponseWriter, status int, param string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if status >= 400 {
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "Invalid " + param, "param": param, "type": "invalid_request_error"}})
	} else {
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`)
	}
}

func TestReasoningCheckAcceptedFormats(t *testing.T) {
	for _, tc := range []struct {
		protocol config.Thinking
		levels   []string
	}{
		{config.ThinkingReasoningEffort, []string{"off", "low", "max"}},
		{config.ThinkingDeepSeek, []string{"off", "on", "low", "high", "max"}},
		{config.ThinkingOpenRouter, []string{"high"}},
		{config.ThinkingQwen, []string{"off", "on"}},
		{config.ThinkingQwenChatTemplate, []string{"on"}},
	} {
		t.Run(string(tc.protocol), func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer test-key" || r.Header.Get("X-Test") != "test-header" {
					t.Error("check did not use the configured endpoint and credentials")
				}
				if body["model"] != "custom:model" || body["max_tokens"] != float64(64) || body["temperature"] != float64(.2) || body["stream"] == true || body["tools"] != nil {
					t.Errorf("unbounded or unexpected request: %v", body)
				}
				msgs, _ := body["messages"].([]any)
				if len(msgs) != 1 || msgs[0].(map[string]any)["content"] != "Reply with the single word OK." {
					t.Error("check sent more than its synthetic prompt")
				}
				// Independent strict gateway: no model-name guesses and no
				// calls to Arkex's request formatter to derive expectations.
				field := map[config.Thinking]string{
					config.ThinkingReasoningEffort: "reasoning_effort", config.ThinkingDeepSeek: "thinking",
					config.ThinkingOpenRouter: "reasoning", config.ThinkingQwen: "enable_thinking",
					config.ThinkingQwenChatTemplate: "chat_template_kwargs",
				}[tc.protocol]
				for _, key := range []string{"reasoning_effort", "thinking", "reasoning", "enable_thinking", "chat_template_kwargs"} {
					if _, exists := body[key]; exists && key != field && (tc.protocol != config.ThinkingDeepSeek || key != "reasoning_effort") {
						checkReply(w, 422, key)
						return
					}
				}
				value, exists := body[field]
				if !exists { // baseline
					checkReply(w, 200, "")
					return
				}
				accepted, param := false, field
				switch tc.protocol {
				case config.ThinkingReasoningEffort:
					accepted = value == "none" || value == "low" || value == "max"
				case config.ThinkingDeepSeek:
					toggle, _ := value.(map[string]any)
					param = "thinking.type"
					accepted = toggle["type"] == "disabled"
					if toggle["type"] == "enabled" {
						effort := body["reasoning_effort"]
						accepted = effort == nil || effort == "low" || effort == "high" || effort == "max"
						param = "reasoning_effort"
					}
				case config.ThinkingOpenRouter:
					reasoning, _ := value.(map[string]any)
					accepted, param = reasoning["effort"] == "high", "reasoning.effort"
				case config.ThinkingQwen:
					_, accepted = value.(bool)
				case config.ThinkingQwenChatTemplate:
					kwargs, _ := value.(map[string]any)
					accepted, param = kwargs["enable_thinking"] == true && kwargs["preserve_thinking"] == true, "chat_template_kwargs.enable_thinking"
				}
				if !accepted {
					checkReply(w, 400, param)
					return
				}
				checkReply(w, 200, "")
			}))
			defer server.Close()
			t.Setenv("ARKEX_CHECK_KEY", "test-key")
			ref := config.ModelRef{Conn: config.Connection{API: config.APIOpenAICompat, BaseURL: server.URL + "/v1", APIKey: "$ARKEX_CHECK_KEY", Headers: map[string]string{"X-Test": "test-header"}, Compat: config.Compat{ExtraBody: map[string]any{"temperature": .2}}}, Model: config.Model{ID: "custom:model"}, Thinking: "high"}
			if tc.protocol == config.ThinkingDeepSeek {
				ref.Model.Compat.Thinking = config.ThinkingDeepSeek // preserve the configured enable/disable format
			}
			got, err := CheckReasoning(t.Context(), ref, nil)
			if err != nil || got.Protocol != tc.protocol || !slices.Equal(got.Levels, tc.levels) {
				t.Fatalf("check = %+v, %v; want %s %v", got, err, tc.protocol, tc.levels)
			}
			if n := requests.Load(); n > ReasoningCheckMaxRequests || n < 4 {
				t.Fatalf("request budget violated: %d", n)
			}
			if ref.Thinking != "high" || len(ref.Model.ReasoningLevels) != 0 || len(ref.Compat().ExtraBody) != 1 {
				t.Fatal("check mutated settings")
			}
		})
	}
}

func TestReasoningCheckInconclusiveAndBudget(t *testing.T) {
	for _, mode := range []string{"permissive", "reject-all", "unrelated-validation", "unrelated-type"} {
		t.Run(mode, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := requests.Add(1)
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if mode == "unrelated-type" {
					// A generic type error must not confirm thinking.type.
					// Valid controls succeed; only sentinel values trigger it.
					b, _ := json.Marshal(body)
					if strings.Contains(string(b), "__arkex_invalid__") {
						checkReply(w, 422, "request type")
						return
					}
				} else if mode != "permissive" && n > 1 {
					param := "temperature"
					if mode == "reject-all" {
						for _, key := range []string{"reasoning_effort", "thinking", "reasoning", "enable_thinking", "chat_template_kwargs"} {
							if body[key] != nil {
								param = key
								break
							}
						}
					}
					checkReply(w, 422, param)
					return
				}
				checkReply(w, 200, "")
			}))
			defer server.Close()
			got, err := CheckReasoning(t.Context(), config.ModelRef{Conn: config.Connection{BaseURL: server.URL + "/v1"}, Model: config.Model{ID: "m"}}, nil)
			if err != nil || len(got.Levels) != 0 {
				t.Fatalf("unverified controls advertised: %+v, %v", got, err)
			}
			if requests.Load() > ReasoningCheckMaxRequests || (mode == "reject-all" && requests.Load() != ReasoningCheckMaxRequests) {
				t.Fatalf("maximum request count = %d, want <= %d", requests.Load(), ReasoningCheckMaxRequests)
			}
		})
	}
}

func TestReasoningCheckFailureDiscardsPartialResults(t *testing.T) {
	for _, status := range []int{401, 403, 429, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := requests.Add(1)
				if n == 2 {
					checkReply(w, 400, "reasoning_effort") // invalid-value control
				} else if n < 4 {
					checkReply(w, 200, "") // baseline, then Off accepted
				} else {
					checkReply(w, status, "SECRET_ECHO_MUST_NOT_BE_SHOWN")
				}
			}))
			defer server.Close()
			got, err := CheckReasoning(t.Context(), config.ModelRef{Conn: config.Connection{BaseURL: server.URL + "/v1"}, Model: config.Model{ID: "m"}}, nil)
			if err == nil || len(got.Levels) != 0 || requests.Load() != 4 || strings.Contains(err.Error(), "SECRET") {
				t.Fatalf("failure leaked a partial result, retried, or exposed body: %+v, %v; requests %d", got, err, requests.Load())
			}
		})
	}
	for _, cancelEarly := range []bool{true, false} {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		var requests atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			<-r.Context().Done()
		}))
		if cancelEarly {
			cancel()
		}
		got, err := CheckReasoning(ctx, config.ModelRef{Conn: config.Connection{BaseURL: server.URL + "/v1"}, Model: config.Model{ID: "m"}}, nil)
		cancel()
		server.Close()
		if len(got.Levels) != 0 || (!errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded)) || requests.Load() > 1 {
			t.Fatalf("cancellation/deadline escaped: %+v, %v", got, err)
		}
	}
}

func TestReasoningRefreshCachesPerModelAndInvalidatesSettings(t *testing.T) {
	var requests atomic.Int32
	var unavailable atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if unavailable.Load() {
			checkReply(w, 429, "SECRET")
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["model"] == "strict" {
			if effort, exists := body["reasoning_effort"]; exists && effort != "low" && effort != "max" {
				checkReply(w, 422, "reasoning_effort")
				return
			}
		}
		checkReply(w, 200, "") // the other model deliberately accepts invalid values
	}))
	defer server.Close()
	path := filepath.Join(t.TempDir(), "config.json")
	conn := config.Connection{Kind: config.KindLLMServer, BaseURL: server.URL + "/v1", Models: []config.Model{
		{ID: "strict"}, {ID: "permissive", Compat: config.Compat{Thinking: config.ThinkingQwen}}, {ID: "disabled", Disabled: true},
	}}
	if err := config.SaveConnection(path, "server", conn, "server/permissive"); err != nil {
		t.Fatal(err)
	}
	refresh := func() error { return RefreshReasoning(t.Context(), path, "server", "", nil) }
	load := func() *config.Config {
		t.Helper()
		cfg, err := config.Read(path)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	if err := refresh(); err != nil {
		t.Fatal(err)
	}
	cfg := load()
	a, _ := cfg.Resolve("server/strict")
	b, _ := cfg.Resolve("server/permissive")
	if !slices.Equal(a.Model.ReasoningLevels, []string{"low", "max"}) || a.Model.Compat.Thinking != config.ThinkingReasoningEffort || !a.Model.ReasoningChecked {
		t.Fatalf("strict capabilities not discovered: %+v", a.Model)
	}
	if levels, _, _ := ReasoningControls(b); len(levels) != 0 || !b.Model.ReasoningChecked {
		t.Fatal("inconclusive discovery invented controls from the model's old preset")
	}
	if cfg.Default != "server/permissive" || cfg.Connections["server"].Models[2].ReasoningRefreshAfter != 0 {
		t.Fatal("discovery changed default selection or probed disabled models")
	}
	if remaining := time.Until(time.Unix(a.Model.ReasoningRefreshAfter, 0)); remaining < 23*time.Hour || remaining > 24*time.Hour {
		t.Fatalf("wrong success TTL: %s", remaining)
	}
	count := requests.Load()
	if err := refresh(); err != nil || requests.Load() != count {
		t.Fatal("fresh cache sent requests", err)
	}
	// Expire only one model: its sibling's cache remains valid. A failed
	// refresh retains known choices and backs off for the entire connection.
	expired := a.Model
	expired.ReasoningRefreshAfter = time.Now().Add(-time.Second).Unix()
	if err := config.SaveReasoning(path, a, expired); err != nil {
		t.Fatal(err)
	}
	unavailable.Store(true)
	if err := refresh(); err == nil || strings.Contains(err.Error(), "SECRET") || requests.Load() != count+1 {
		t.Fatal("rate limit did not stop discovery safely", err)
	}
	a, _ = load().Resolve("server/strict")
	if !slices.Equal(a.Model.ReasoningLevels, []string{"low", "max"}) || !a.Model.ReasoningChecked {
		t.Fatal("failure replaced the usable cache")
	}
	if remaining := time.Until(time.Unix(a.Model.ReasoningRefreshAfter, 0)); remaining < 14*time.Minute || remaining > 15*time.Minute {
		t.Fatalf("wrong retry backoff: %s", remaining)
	}
	if err := refresh(); err != nil || requests.Load() != count+1 {
		t.Fatal("failure retried during backoff", err)
	}
	// Credential edits invalidate both models even during backoff. A rate
	// limit on the first model must not trigger another probe for its sibling.
	conn = load().Connections["server"]
	conn.APIKey = "replacement-test-key"
	if err := config.SaveConnection(path, "server", conn, ""); err != nil {
		t.Fatal(err)
	}
	if err := refresh(); err == nil || requests.Load() != count+2 {
		t.Fatal("changed credentials did not invalidate the cache, or hammered a failing server", err)
	}
	if err := refresh(); err != nil || requests.Load() != count+2 {
		t.Fatal("connection failure failed to back off the sibling", err)
	}
	unavailable.Store(false)
	conn = load().Connections["server"]
	conn.Headers = map[string]string{"X-Route": "new-deployment"}
	if err := config.SaveConnection(path, "server", conn, ""); err != nil {
		t.Fatal(err)
	}
	if err := refresh(); err != nil || requests.Load() <= count+2 {
		t.Fatal("changed headers did not invalidate discovery", err)
	}
}

func TestReasoningRefreshSerializesAndRejectsStaleResults(t *testing.T) {
	for _, change := range []string{"none", "edit", "delete", "cancel", "disable sibling"} {
		t.Run(change, func(t *testing.T) {
			var requests atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 {
					close(started)
					select {
					case <-release:
					case <-r.Context().Done():
					}
				}
				checkReply(w, 200, "")
			}))
			defer server.Close()
			path := filepath.Join(t.TempDir(), "config.json")
			conn := config.Connection{Kind: config.KindLLMServer, BaseURL: server.URL + "/v1", Models: []config.Model{{ID: "a"}, {ID: "b"}}}
			if err := config.SaveConnection(path, "server", conn, "server/a"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			modelID := "a"
			if change == "disable sibling" {
				modelID = ""
			}
			go func() { done <- RefreshReasoning(ctx, path, "server", modelID, nil) }()
			<-started
			// A second process/session neither duplicates probes nor waits for
			// the first model's potentially long-running inference.
			if err := RefreshReasoning(t.Context(), path, "server", "a", nil); err != nil || requests.Load() != 1 {
				t.Error("duplicate discovery escaped the lock", err)
			}
			switch change {
			case "edit":
				conn.BaseURL = "https://replacement.invalid/v1"
				if err := config.SaveConnection(path, "server", conn, ""); err != nil {
					t.Fatal(err)
				}
			case "delete":
				if err := config.RemoveConnection(path, "server"); err != nil {
					t.Fatal(err)
				}
			case "cancel":
				cancel()
			case "disable sibling":
				if err := config.SetDisabled(path, "server", "b", true); err != nil {
					t.Fatal(err)
				}
			}
			close(release)
			err := <-done
			success := change == "none" || change == "disable sibling"
			if success != (err == nil) {
				t.Fatalf("change %s: unexpected result %v", change, err)
			}
			cfg, err := config.Read(path)
			if err != nil {
				t.Fatal(err)
			}
			current, exists := cfg.Connections["server"]
			if change == "delete" {
				if exists {
					t.Fatal("discovery resurrected a deleted connection")
				}
				return
			}
			if current.BaseURL != conn.BaseURL || current.Models[1].ReasoningRefreshAfter != 0 {
				t.Fatal("discovery changed an edited endpoint or an unrequested sibling")
			}
			if success != current.Models[0].ReasoningChecked {
				t.Fatal("stale or cancelled results were persisted")
			}
		})
	}
}
