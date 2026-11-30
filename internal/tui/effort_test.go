package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/fantasy"
	"github.com/attrition-tech/arkex/internal/agent"
	"github.com/attrition-tech/arkex/internal/chatgpt"
	"github.com/attrition-tech/arkex/internal/config"
	"github.com/attrition-tech/arkex/internal/provider"
	"github.com/attrition-tech/arkex/internal/session"
)

func effortModel(t *testing.T) *model {
	m, _ := testModel(t)
	m.o.Connect = nil // a standalone agent; connection transitions have separate tests
	t.Setenv("ARKEX_HOME", t.TempDir())
	ref := config.ModelRef{ConnID: "custom", Conn: config.Connection{Kind: config.KindLLMServer, API: config.APIOpenAICompat, BaseURL: "https://custom.example/v1", Compat: config.Compat{Thinking: config.ThinkingReasoningEffort}}, Model: config.Model{ID: "custom-model", Reasoning: true, ReasoningLevels: []string{"low", "medium", "high", "xhigh"}}}
	lm, err := provider.Open(t.Context(), ref, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.connection = Connection{Name: ref.String(), Agent: &agent.Agent{Model: lm}}
	m.layout()
	return m
}

func TestEffortSelectionAndResume(t *testing.T) {
	m := effortModel(t)
	m.connection.Agent.SetMessages([]fantasy.Message{fantasy.NewUserMessage("keep this conversation")})
	m.session = session.New(m.o.Cwd)
	m.setEffort("xhigh")
	if m.connection.Agent.Model.Ref.Thinking != "xhigh" || len(m.connection.Agent.Messages()) != 1 {
		t.Fatal("selection reset conversation")
	}
	saved, err := session.Load(m.o.Cwd, m.session.ID)
	if err != nil || saved.Effort == nil || *saved.Effort != "xhigh" {
		t.Fatalf("selection not saved: %v", err)
	}
	m.running = true
	m.setEffort("low")
	if m.connection.Agent.Model.Ref.Thinking != "xhigh" {
		t.Fatal("changed in-flight options")
	}
	m.running = false
	m.setEffort("off")
	if m.connection.Agent.Model.Ref.Thinking != "xhigh" {
		t.Fatal("unsupported off accepted")
	}
	if err := m.connection.Agent.Model.SetThinking("low"); err != nil {
		t.Fatal(err)
	}
	m.resume(saved.ID)
	if m.connection.Agent.Model.Ref.Thinking != "xhigh" {
		t.Fatal("resume lost effort")
	}
	m.setEffort("default")
	saved, err = session.Load(m.o.Cwd, m.session.ID)
	if err != nil || saved.Effort == nil || *saved.Effort != "" {
		t.Fatal("Default not persisted distinctly from legacy")
	}
	if err := m.connection.Agent.Model.SetThinking("high"); err != nil {
		t.Fatal(err)
	}
	m.resume(saved.ID)
	if m.connection.Agent.Model.Ref.Thinking != "" {
		t.Fatal("Default did not restore")
	}
}

func TestEffortResumeModelBoundaries(t *testing.T) {
	m := effortModel(t)
	m.connection.Agent.Model.Ref.Model.ID = "custom:model"
	m.connection.Agent.Model.Ref.Model.ReasoningLevels = []string{"low", "high"}
	m.session = session.New(m.o.Cwd)
	m.connection.Agent.SetMessages([]fantasy.Message{fantasy.NewUserMessage("saved history")})
	m.setEffort("high")
	id := m.session.ID
	if err := m.connection.Agent.Model.SetThinking("low"); err != nil {
		t.Fatal(err)
	}
	m.resume(id)
	if m.connection.Agent.Model.Ref.Thinking != "high" {
		t.Fatal("colon in model ID prevented restore")
	}
	m.connection.Agent.Model.Ref.Model.ID = "different:model"
	if err := m.connection.Agent.Model.SetThinking("low"); err != nil {
		t.Fatal(err)
	}
	m.resume(id)
	if m.connection.Agent.Model.Ref.Thinking != "low" {
		t.Fatal("restored effort onto a different model")
	}
	m.connection.Agent.Model.Ref.Model.ID = "custom:model"
	m.connection.Agent.Model.Ref.Model.ReasoningLevels = []string{"low"}
	m.resume(id)
	if m.connection.Agent.Model.Ref.Thinking != "low" || m.pal == nil {
		t.Fatal("unavailable saved effort must ask rather than silently reset")
	}
}

func TestEffortMenuAndVisibilityAreSeparate(t *testing.T) {
	m := effortModel(t)
	items := effortItems(m)
	if titles(items) != "Default|Low|Medium|High|Xhigh" || !strings.Contains(items[0].detail, "always on") {
		t.Fatalf("menu: %+v", items)
	}
	m.openPaletteSub("Reasoning effort", items)
	typeKeys(m, "down", "enter")
	if m.connection.Agent.Model.Ref.Thinking != "low" || m.pal != nil {
		t.Fatal("keyboard selection failed")
	}
	reasoning := newBlock(blockReasoning, "Consider the alternatives.")
	m.blocks = append(m.blocks, reasoning)
	m.toggleDetail(reasoning)
	if m.openDetail != reasoning || m.connection.Agent.Model.Ref.Thinking != "low" {
		t.Fatal("display toggle changed inference")
	}
	m.connection.Agent.Model.Ref.Conn.BaseURL = "http://localhost:1/v1"
	m.connection.Agent.Model.Ref.Model.ReasoningLevels = nil
	m.connection.Agent.Model.Ref.Conn.Compat.Thinking = config.ThinkingQwen
	if got := titles(effortItems(m)); got != "Default|Off|On" {
		t.Fatal(got)
	}
	m.connection.Agent.Model.Ref.Conn.Compat.Thinking = ""
	items = effortItems(m)
	if len(items) != 1 || !strings.Contains(items[0].detail, "not advertised") {
		t.Fatal("unknown model offered fake controls")
	}
}

func TestDiscoveredReasoningIsSaved(t *testing.T) {
	m, _, _, _ := subscriptionModel(t)
	typeKeys(m, "a", "right")
	if !m.buildDraft() {
		t.Fatal("draft")
	}
	p := m.panel
	p.catalog = map[string]chatgpt.Model{"discovered": {ID: "discovered", Reasoning: "low", ReasoningLevels: []string{"off", "low", "high"}}}
	m.saveDraft([]string{"discovered"})
	cfg, err := config.Load(m.o.Cwd)
	if err != nil {
		t.Fatal(err)
	}
	md := cfg.Connections["chatgpt"].Models[0]
	if strings.Join(md.ReasoningLevels, ",") != "off,low,high" || md.ReasoningDefault != "low" {
		t.Fatalf("discovery discarded: %+v", md)
	}
	// Fetching again must not overwrite an existing manual capability list.
	m.openEdit("chatgpt")
	if !m.buildDraft() {
		t.Fatal("edit draft")
	}
	p.catalog = map[string]chatgpt.Model{"discovered": {ID: "discovered", Reasoning: "medium", ReasoningLevels: []string{"medium"}}}
	m.saveDraft([]string{"discovered"})
	cfg, err = config.Load(m.o.Cwd)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(cfg.Connections["chatgpt"].Models[0].ReasoningLevels, ",") != "off,low,high" {
		t.Fatal("overwrote configured controls")
	}
}

func TestAutomaticReasoningDiscoveryAndIdleApplication(t *testing.T) {
	m := effortModel(t)
	var requests atomic.Int32
	var allowMax atomic.Bool
	allowMax.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		allowed := []any{"low"}
		if allowMax.Load() {
			allowed = append(allowed, "max")
		}
		if body["model"] == "sibling" {
			allowed = []any{"high"}
		}
		if effort, ok := body["reasoning_effort"]; ok && !slices.Contains(allowed, effort) {
			w.WriteHeader(400)
			_, _ = fmt.Fprint(w, `{"error":{"message":"Invalid reasoning_effort","param":"reasoning_effort"}}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"choices":[{"message":{"content":"OK"},"finish_reason":"stop"}]}`)
	}))
	defer server.Close()
	mdl := m.connection.Agent.Model
	mdl.Ref.Conn.BaseURL = server.URL + "/v1"
	mdl.Ref.Conn.Models = []config.Model{mdl.Ref.Model, {ID: "sibling", ReasoningLevels: []string{"high"}}}
	m.o.ConfigPath, _ = config.GlobalPath()
	if err := config.SaveConnection(m.o.ConfigPath, "custom", mdl.Ref.Conn, "custom/sibling"); err != nil {
		t.Fatal(err)
	}
	m.connection.Agent.SetMessages([]fantasy.Message{fantasy.NewUserMessage("PRIVATE CONVERSATION")})
	m.session = session.New(m.o.Cwd)
	m.setEffort("low")
	beforeHistory, beforeRef := m.connection.Agent.Messages(), mdl.Ref
	h := &harness{model: m}
	m.send = h.enqueue
	m.running = true
	m.command("/effort")
	h.drive(m.refreshReasoning(""))
	cfg, err := config.Load(m.o.Cwd)
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Connections["custom"].Models[0]
	if !got.ReasoningChecked || !slices.Equal(got.ReasoningLevels, []string{"low", "max"}) || cfg.Default != "custom/sibling" || !slices.Equal(cfg.Connections["custom"].Models[1].ReasoningLevels, []string{"high"}) || !cfg.Connections["custom"].Models[1].ReasoningChecked {
		t.Fatalf("discovery did not automatically save each model's own controls: %+v", cfg)
	}
	if !reflect.DeepEqual(mdl.Ref, beforeRef) || !reflect.DeepEqual(beforeHistory, m.connection.Agent.Messages()) {
		t.Fatal("background discovery changed an in-flight request or history")
	}
	count := requests.Load()
	_, done := m.Update(runDoneMsg{err: context.Canceled})
	h.drive(done)
	if requests.Load() != count || mdl.Ref.Thinking != "low" || titles(effortItems(m)) != "Default|Low|Max" || !strings.Contains(effortItems(m)[0].detail, "accepted by server") {
		t.Fatal("idle refresh lost a valid choice, exposed manual actions, or ignored the cache")
	}
	m.command("/effort")
	for _, width := range []int{120, 60, 40} {
		m.Update(tea.WindowSizeMsg{Width: width, Height: 30})
		frameLines(t, m, "automatically discovered reasoning")
	}
	m.setEffort("max")
	if mdl.Ref.Thinking != "max" {
		t.Fatal("discovered effort could not be selected")
	}
	// An edited/deleted connection cancels discovery without opening a modal
	// or sending even its baseline. Force expiry so cancellation, not the cache,
	// is what prevents another request.
	ref, _ := cfg.Resolve("custom/custom-model")
	expired := ref.Model
	expired.ReasoningRefreshAfter = 1
	if err := config.SaveReasoning(m.o.ConfigPath, ref, expired); err != nil {
		t.Fatal(err)
	}
	cmd := m.refreshReasoning("")
	m.cancelReasoning("custom")
	h.drive(cmd)
	if requests.Load() != count || mdl.Ref.Thinking != "max" {
		t.Fatal("cancelled discovery sent a request or changed the model")
	}
	// Another process learns that Max disappeared. Reuse its cache without
	// another probe, preserve learned context/history, and save a visible
	// fallback rather than continuing to send the removed setting.
	allowMax.Store(false)
	if err := provider.RefreshReasoning(t.Context(), m.o.ConfigPath, "custom", "custom-model", nil); err != nil {
		t.Fatal(err)
	}
	count = requests.Load()
	mdl.Ref.Model.ContextWindow = 42000
	m.send = nil
	for _, msg := range runCmd(m.refreshReasoning("")) {
		m.Update(msg)
	}
	if requests.Load() != count || mdl.Ref.Thinking != "" || mdl.Ref.Model.ContextWindow != 42000 || !strings.Contains(m.flashText, "no longer available") || !reflect.DeepEqual(beforeHistory, m.connection.Agent.Messages()) {
		t.Fatal("shared-cache refresh failed to safely replace a removed effort")
	}
	saved, err := session.Load(m.o.Cwd, m.session.ID)
	if err != nil || saved.Effort == nil || *saved.Effort != "" {
		t.Fatal("fallback was not saved", err)
	}
}
