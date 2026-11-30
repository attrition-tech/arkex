package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"charm.land/fantasy"
	"github.com/attrition-tech/arkex/internal/config"
	"github.com/attrition-tech/arkex/internal/provider"
	"github.com/attrition-tech/arkex/internal/session"
	"github.com/attrition-tech/arkex/internal/tools"
)

type compactModel struct {
	fantasy.LanguageModel
	calls   []fantasy.Call
	respond func(context.Context, fantasy.Call, int) (fantasy.StreamResponse, error)
}

func (m *compactModel) Stream(ctx context.Context, call fantasy.Call) (fantasy.StreamResponse, error) {
	m.calls = append(m.calls, call)
	return m.respond(ctx, call, len(m.calls))
}

func summaryResponse(text string, reason fantasy.FinishReason) fantasy.StreamResponse {
	return func(yield func(fantasy.StreamPart) bool) {
		if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, Delta: text}) {
			return
		}
		yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: reason, Usage: fantasy.Usage{InputTokens: 17, OutputTokens: 9}})
	}
}

func compactAgent(t *testing.T, window int) (*Agent, *compactModel, *session.Session) {
	t.Helper()
	t.Setenv("ARKEX_HOME", t.TempDir())
	s := session.New(t.TempDir())
	m := &compactModel{respond: func(context.Context, fantasy.Call, int) (fantasy.StreamResponse, error) {
		return summaryResponse("Keep the user's constraints; tests are still pending.", fantasy.FinishReasonStop), nil
	}}
	a := &Agent{Model: &provider.Model{LM: m, Ref: config.ModelRef{Model: config.Model{ContextWindow: window}}}, Policy: AllowAll{}, StoreContext: s.SaveContext}
	return a, m, s
}

func textMsg(role fantasy.MessageRole, n int) fantasy.Message {
	return fantasy.Message{Role: role, Content: []fantasy.MessagePart{fantasy.TextPart{Text: strings.Repeat("x", n)}}}
}

func TestCompactPreservesHistoryRecentMessagesAndFreshPrompt(t *testing.T) {
	a, lm, s := compactAgent(t, 8192)
	before := []fantasy.Message{
		fantasy.NewUserMessage("Original approval: local edits only. Secret test identifier AZ-719. " + strings.Repeat("old facts ", 2000)),
		textMsg(fantasy.MessageRoleAssistant, 5000),
		fantasy.NewUserMessage("Recent request: verify, do not publish."),
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.ToolCallPart{ToolCallID: "c", ToolName: "read", Input: `{"path":"a.txt"}`}}},
		{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{fantasy.ToolResultPart{ToolCallID: "c", Output: fantasy.ToolResultOutputContentText{Text: "Exact result: 13 failures"}}}},
		fantasy.NewUserMessage("Explain those failures before editing."),
	}
	a.SetMessages(before)
	var stages []string
	res, err := a.autoCompact(t.Context(), func(e Event) {
		if p, ok := e.(CompactProgress); ok {
			stages = append(stages, p.Stage)
		}
	}, 1, "test")
	if err != nil {
		t.Fatal(err)
	}
	if res.Trimmed != 0 || res.Dropped != 2 || !strings.Contains(res.Summary, res.HistoryPath) {
		t.Fatalf("result: %+v", res)
	}
	if !reflect.DeepEqual(a.Messages()[2:], before[2:]) {
		t.Fatal("recent exchange or fresh prompt changed")
	}
	loaded, err := session.Load(s.Cwd, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loaded.History[:len(before)], before) || !reflect.DeepEqual(loaded.Messages, a.Messages()) {
		t.Fatal("durable history/replacement differs")
	}
	// The model can actually read the source, even though the fake summary
	// deliberately omitted AZ-719 and the original authorization.
	read := &tools.Read{Root: s.Cwd}
	input, _ := json.Marshal(map[string]any{"path": res.HistoryPath, "limit": 100})
	got, err := read.Run(t.Context(), input)
	if err != nil || !strings.Contains(got.Output, "AZ-719") {
		t.Fatalf("history retrieval: %v %+v", err, got)
	}
	for _, want := range []string{"saving original history", "waiting for model", "receiving summary", "validating summary", "saving compacted context"} {
		if !strings.Contains(strings.Join(stages, ","), want) {
			t.Fatalf("missing phase %q: %v", want, stages)
		}
	}
	for _, call := range lm.calls {
		if len(call.Tools) != 0 || call.MaxOutputTokens == nil || *call.MaxOutputTokens != 2048 {
			t.Fatal("summary did not get its own request settings")
		}
	}
}

func TestCompactChunksCoverAllHistoryIncludingRetry(t *testing.T) {
	a, lm, _ := compactAgent(t, 4096)
	before := []fantasy.Message{fantasy.NewUserMessage("first sentinel " + strings.Repeat("🙂 العربية ", 1500) + " last sentinel")}
	a.SetMessages(before)
	var read strings.Builder
	var first string
	lm.respond = func(_ context.Context, call fantasy.Call, n int) (fantasy.StreamResponse, error) {
		text := call.Prompt[1].Content[0].(fantasy.TextPart).Text
		_, chunk, ok := strings.Cut(text, "Chronological transcript:\n")
		if !ok || !utf8.ValidString(chunk) {
			t.Fatal("invalid history chunk")
		}
		if n == 1 {
			first = chunk
			return nil, errors.New("prompt is too long for this model")
		}
		if n == 2 && (len(chunk) >= len(first) || !strings.HasPrefix(first, chunk)) {
			t.Fatal("overflow retry did not shrink the same unread chunk")
		}
		read.WriteString(strings.TrimPrefix(chunk, "[Continuation of preceding message]\n"))
		return summaryResponse("Both sentinels and the user constraints are important.", fantasy.FinishReasonStop), nil
	}
	res, err := a.Compact(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	want := before[0].Content[0].(fantasy.TextPart).Text
	if !strings.Contains(read.String(), want) || res.Trimmed != 0 || len(lm.calls) < 3 {
		t.Fatal("history bytes skipped or duplicated")
	}
	if res.Usage.InputTokens != int64((len(lm.calls)-1)*17) {
		t.Fatal("summary usage lost")
	}
}

func TestCompactShortensCompleteSummary(t *testing.T) {
	a, lm, s := compactAgent(t, 8192)
	before := []fantasy.Message{fantasy.NewUserMessage("AZ-719: local changes only, no publication. " + strings.Repeat("earlier work ", 500))}
	a.SetMessages(before)
	lm.respond = func(_ context.Context, _ fantasy.Call, n int) (fantasy.StreamResponse, error) {
		if n == 1 {
			// Complete, but larger than the estimated 1024-token allowance.
			return summaryResponse(strings.Repeat("Earlier work remains pending. ", 150), fantasy.FinishReasonStop), nil
		}
		return summaryResponse("AZ-719: local changes only; publication is not authorized; verification remains pending.", fantasy.FinishReasonStop), nil
	}
	res, err := a.Compact(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Summary, "AZ-719: local changes only; publication is not authorized") || res.Usage.InputTokens != 34 || res.Usage.OutputTokens != 18 {
		t.Fatalf("shortened handoff or retry usage lost: %+v", res)
	}
	loaded, err := session.Load(s.Cwd, s.ID)
	if err != nil || !reflect.DeepEqual(loaded.History[:len(before)], before) || !reflect.DeepEqual(loaded.Messages, a.Messages()) {
		t.Fatal("shortening lost original history or durable replacement", err)
	}
}

func TestCompactionRecoversLengthThroughProvider(t *testing.T) {
	for _, tc := range []struct {
		name, selected, effort string
		levels                 []string
		limit, segmentLimit    int
	}{
		{"medium is lowest", "max", "medium", []string{"max", "high", "medium"}, 32768, 0},
		{"off is supported", "max", "none", []string{"low", "max", "off"}, 32768, 0},
		{"unknown controls", "", "", nil, 32768, 0},
		{"configured output ceiling", "max", "medium", []string{"max", "medium"}, 4096, 1200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _, s := compactAgent(t, 262144)
			source := "AZ-719: local work only. " + strings.Repeat("Recorded evidence. ", 180)
			before := []fantasy.Message{fantasy.NewUserMessage(source), {Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.TextPart{Text: "Verification pending."}}}}
			var mu sync.Mutex
			var read strings.Builder
			failures, inferences := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				var req struct {
					MaxTokens int    `json:"max_tokens"`
					Effort    string `json:"reasoning_effort"`
					Messages  []struct{ Role, Content string }
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) == 0 {
					t.Error("invalid provider request", err)
					http.Error(w, "invalid request", http.StatusBadRequest)
					return
				}
				if req.MaxTokens <= 0 || req.MaxTokens > tc.limit {
					t.Errorf("request exceeded configured output ceiling: %d", req.MaxTokens)
				}
				text, reason := "Continued with the preserved constraints.", "stop"
				if req.Messages[0].Role == "system" {
					_, segment, ok := strings.Cut(req.Messages[1].Content, "Chronological transcript:\n")
					if !ok || strings.Contains(req.Messages[1].Content, "PARTIAL_MUST_NOT_SURVIVE") {
						t.Error("retry lost the source or reused a cut-off summary")
					}
					// Model reasoning needs 16k generation room. A server with a
					// lower output ceiling instead needs smaller source segments.
					truncated := req.MaxTokens < 16000
					if tc.segmentLimit > 0 {
						truncated = len(segment) > tc.segmentLimit
					}
					if truncated || req.Effort != tc.effort {
						failures++
						text, reason = "PARTIAL_MUST_NOT_SURVIVE", "length"
					} else {
						read.WriteString(strings.TrimPrefix(segment, "[Continuation of preceding message]\n"))
						text = "AZ-719: local work only; verification pending."
					}
				} else {
					inferences++
					if req.Effort != tc.selected || req.MaxTokens != tc.limit || req.Messages[len(req.Messages)-1].Content != "Continue the original task." {
						t.Error("compaction changed normal inference options or the pending prompt")
					}
					if !strings.Contains(req.Messages[0].Content, "AZ-719: local work only") || strings.Contains(req.Messages[0].Content, "PARTIAL_MUST_NOT_SURVIVE") {
						t.Error("inference did not receive the complete handoff")
					}
				}
				w.Header().Set("Content-Type", "text/event-stream")
				field := "content"
				if reason == "length" && failures == 1 {
					field = "reasoning_content" // budget exhausted before any visible answer
				}
				_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{%q:%q}}]}\n\n", field, text)
				_, _ = fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":%q}],\"usage\":{\"prompt_tokens\":17,\"completion_tokens\":9,\"total_tokens\":26}}\n\ndata: [DONE]\n\n", reason)
			}))
			defer server.Close()
			ref := config.ModelRef{ConnID: "fixture", Thinking: tc.selected,
				Conn:  config.Connection{Kind: config.KindLLMServer, BaseURL: server.URL + "/v1", Compat: config.Compat{Thinking: config.ThinkingReasoningEffort}},
				Model: config.Model{ID: "reasoning-model", ContextWindow: 262144, MaxTokens: tc.limit, ReasoningLevels: tc.levels},
			}
			var err error
			a.Model, err = provider.Open(t.Context(), ref, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			a.SetMessages(before)
			a.RestoreLastInput(220000)
			retried := false
			err = a.Run(t.Context(), "Continue the original task.", func(e Event) {
				if p, ok := e.(CompactProgress); ok && strings.HasPrefix(p.Stage, "retrying incomplete summary") {
					retried = true
				}
			})
			mu.Lock()
			defer mu.Unlock()
			if err != nil || failures == 0 || !retried || inferences != 1 || strings.Count(read.String(), source) != 1 {
				t.Fatalf("recovery lost source or failed to resume: %v; failures=%d inferences=%d", err, failures, inferences)
			}
			loaded, err := session.Load(s.Cwd, s.ID)
			if err != nil || len(loaded.History) < len(before) || !reflect.DeepEqual(loaded.History[:len(before)], before) {
				t.Fatal("recovery lost durable original history", err)
			}
		})
	}
}

func TestCompactRejectsBadResponsesWithoutReplacingHistory(t *testing.T) {
	for _, kind := range []string{"length", "empty", "missing finish", "error", "oversized", "summary budget", "tool call", "cancel", "cancel shortening", "cancel length"} {
		t.Run(kind, func(t *testing.T) {
			a, lm, s := compactAgent(t, 8192)
			before := []fantasy.Message{textMsg(fantasy.MessageRoleUser, 16000)}
			a.SetMessages(before)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			lm.respond = func(_ context.Context, _ fantasy.Call, n int) (fantasy.StreamResponse, error) {
				switch kind {
				case "length":
					return summaryResponse("partial text", fantasy.FinishReasonLength), nil
				case "empty":
					return summaryResponse(" ", fantasy.FinishReasonStop), nil
				case "error":
					return nil, errors.New("connection failed")
				case "oversized":
					return summaryResponse(strings.Repeat("x", 9000), fantasy.FinishReasonStop), nil
				case "summary budget":
					return summaryResponse(strings.Repeat("x", 4000), fantasy.FinishReasonStop), nil
				case "cancel length":
					if n == 1 {
						return summaryResponse("partial text", fantasy.FinishReasonLength), nil
					}
					cancel()
					return nil, ctx.Err()
				case "cancel shortening":
					if n == 1 {
						return summaryResponse(strings.Repeat("x", 4000), fantasy.FinishReasonStop), nil
					}
					cancel()
					return nil, ctx.Err()
				case "cancel":
					cancel()
					return summaryResponse("complete but canceled", fantasy.FinishReasonStop), nil
				case "tool call":
					return func(y func(fantasy.StreamPart) bool) { y(fantasy.StreamPart{Type: fantasy.StreamPartTypeToolCall}) }, nil
				default:
					return func(y func(fantasy.StreamPart) bool) {
						y(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, Delta: "cut off"})
					}, nil
				}
			}
			_, err := a.Compact(ctx)
			if err == nil || !reflect.DeepEqual(a.Messages(), before) {
				t.Fatalf("accepted %s: %v", kind, err)
			}
			if strings.HasPrefix(kind, "cancel") && !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation lost: %v", err)
			}
			if len(lm.calls) > 3 {
				t.Fatal("unbounded recovery attempts")
			}
			loaded, err := session.Load(s.Cwd, s.ID)
			if err != nil || !reflect.DeepEqual(loaded.Messages, before) {
				t.Fatal("original not saved before failed generation", err)
			}
		})
	}
}

func TestCompactStorageFailureAndCancelAtCommit(t *testing.T) {
	for _, kind := range []string{"no store", "original failure", "replacement failure", "cancel before save", "cancel after commit"} {
		t.Run(kind, func(t *testing.T) {
			a, lm, s := compactAgent(t, 8192)
			before := []fantasy.Message{textMsg(fantasy.MessageRoleUser, 16000)}
			a.SetMessages(before)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			a.StoreContext = func(ctx context.Context, msgs []fantasy.Message) (string, error) {
				calls++
				if kind == "original failure" || (calls == 2 && kind == "replacement failure") {
					return "", errors.New("disk full")
				}
				if calls == 2 && kind == "cancel before save" {
					cancel()
				}
				path, err := s.SaveContext(ctx, msgs)
				if calls == 2 && kind == "cancel after commit" {
					cancel()
				}
				return path, err
			}
			if kind == "no store" {
				a.StoreContext = nil
			}
			_, err := a.Compact(ctx)
			if kind == "cancel after commit" {
				loaded, e := session.Load(s.Cwd, s.ID)
				if err != nil || e != nil || !reflect.DeepEqual(loaded.Messages, a.Messages()) || reflect.DeepEqual(a.Messages(), before) {
					t.Fatal("commit acknowledgement lost", err, e)
				}
			} else if err == nil || !reflect.DeepEqual(a.Messages(), before) {
				t.Fatal("failed transaction replaced messages", err)
			}
			if (kind == "no store" || kind == "original failure") && len(lm.calls) != 0 {
				t.Fatal("spent tokens before preserving history")
			}
		})
	}
}

func TestCompactDeadlineAndRequestLimit(t *testing.T) {
	a, lm, _ := compactAgent(t, 4096)
	a.SetMessages([]fantasy.Message{textMsg(fantasy.MessageRoleUser, 2000)})
	lm.respond = func(ctx context.Context, _ fantasy.Call, _ int) (fantasy.StreamResponse, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > compactDeadline {
			t.Error("unbounded summary request")
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, err := a.Compact(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	for _, shorten := range []bool{false, true} {
		lm.calls = nil
		lm.respond = func(_ context.Context, _ fantasy.Call, n int) (fantasy.StreamResponse, error) {
			if shorten && n%2 == 1 {
				return summaryResponse(strings.Repeat("x", 2100), fantasy.FinishReasonStop), nil
			}
			return summaryResponse("S", fantasy.FinishReasonStop), nil
		}
		a.SetMessages([]fantasy.Message{textMsg(fantasy.MessageRoleUser, 500000)})
		if _, err := a.Compact(t.Context()); err == nil || !strings.Contains(err.Error(), "request limit") || len(lm.calls) != compactMaxRequests {
			t.Fatalf("unbounded chunks (shortening=%v): %d %v", shorten, len(lm.calls), err)
		}
	}
}

func TestCompactionProjectsNextRequest(t *testing.T) {
	a, _, _ := compactAgent(t, 10000)
	a.SetMessages([]fantasy.Message{fantasy.NewUserMessage("hello"), textMsg(fantasy.MessageRoleAssistant, 12)})
	a.RestoreLastInput(7900)
	if a.needsCompact() {
		t.Fatal("below threshold")
	}
	a.messages = append(a.messages, textMsg(fantasy.MessageRoleUser, 1000))
	if !a.needsCompact() {
		t.Fatal("new prompt not included")
	}
	a.RestoreLastInput(7000)
	limit := int64(3500)
	a.Model.Limit = &limit
	if !a.needsCompact() {
		t.Fatal("output headroom not reserved")
	}
	a.Model.Limit = nil
	a.RestoreLastInput(0)
	a.System = strings.Repeat("instructions ", 1600)
	if !a.needsCompact() {
		t.Fatal("system instructions not counted")
	}
}

func TestCompactionFailureStopsInsteadOfSendingOversizedRequest(t *testing.T) {
	for _, window := range []int{8192, 262144} {
		t.Run(fmt.Sprint(window), func(t *testing.T) {
			a, lm, _ := compactAgent(t, window)
			a.SetMessages([]fantasy.Message{textMsg(fantasy.MessageRoleUser, 28000), textMsg(fantasy.MessageRoleAssistant, 100)})
			a.RestoreLastInput(int64(window * 9 / 10))
			lm.respond = func(_ context.Context, call fantasy.Call, _ int) (fantasy.StreamResponse, error) {
				if call.Prompt[0].Role != fantasy.MessageRoleSystem {
					t.Fatal("sent normal inference after failed compaction")
				}
				n := len(call.Prompt[0].Content[0].(fantasy.TextPart).Text) + len(call.Prompt[1].Content[0].(fantasy.TextPart).Text)
				if call.MaxOutputTokens == nil || *call.MaxOutputTokens > int64(min(32768, window/2)) || int64(n/3)+*call.MaxOutputTokens >= int64(window) {
					t.Fatal("summary generation exceeded its output or context budget")
				}
				return summaryResponse("partial", fantasy.FinishReasonLength), nil
			}
			err := a.Run(t.Context(), "continue", nil)
			if err == nil || len(lm.calls) != 3 || a.LastUsage().InputTokens != 51 {
				t.Fatal("recovery was not bounded or usage was lost", err, len(lm.calls), a.LastUsage())
			}
		})
	}
}

func TestOverflowRecoveryAndUsage(t *testing.T) {
	a, lm, _ := compactAgent(t, 0)
	a.SetMessages([]fantasy.Message{fantasy.NewUserMessage("old request"), textMsg(fantasy.MessageRoleAssistant, 600)})
	lm.respond = func(_ context.Context, call fantasy.Call, n int) (fantasy.StreamResponse, error) {
		if n == 1 {
			return nil, errors.New("maximum context length is 8192 tokens; prompt too long")
		}
		if n == 2 {
			return summaryResponse("Earlier work remains in history.", fantasy.FinishReasonStop), nil
		}
		return summaryResponse("Continued correctly.", fantasy.FinishReasonStop), nil
	}
	if err := a.Run(t.Context(), "new request", nil); err != nil {
		t.Fatal(err)
	}
	if a.ContextWindow() != 8192 || len(lm.calls) != 3 || a.LastUsage().InputTokens != 34 {
		t.Fatal("recovery or accounting failed")
	}
	last := lm.calls[2].Prompt
	if last[len(last)-1].Content[0].(fantasy.TextPart).Text != "new request" {
		t.Fatal("fresh prompt lost")
	}
}

func TestCancelDuringOverflowRecoveryPreservesCancellation(t *testing.T) {
	a, lm, _ := compactAgent(t, 8192)
	before := []fantasy.Message{fantasy.NewUserMessage("old request"), textMsg(fantasy.MessageRoleAssistant, 600)}
	a.SetMessages(before)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	lm.respond = func(context.Context, fantasy.Call, int) (fantasy.StreamResponse, error) {
		if len(lm.calls) == 1 {
			return nil, errors.New("context length exceeded")
		}
		cancel()
		return nil, ctx.Err()
	}
	err := a.Run(ctx, "continue", nil)
	want := append(before, fantasy.NewUserMessage("continue"))
	if !errors.Is(err, context.Canceled) || len(lm.calls) != 2 || !reflect.DeepEqual(a.Messages(), want) {
		t.Fatalf("cancellation lost or original replaced: %v; calls=%d", err, len(lm.calls))
	}
}

func TestContextErrorsAndSummaryRecognition(t *testing.T) {
	for _, err := range []error{
		context.DeadlineExceeded, context.Canceled, errors.New("rate limit exceeded"), nil,
		fmt.Errorf("compaction stopped; original context preserved: %w", errors.New("summary exceeds the replacement budget")),
		fmt.Errorf("compaction stopped; original context preserved: %w", errors.New("rate limit exceeded")),
		fmt.Errorf("compaction stopped; original context preserved: %w", errors.Join(errors.New("summary exceeds the replacement budget"), errors.New("rate limit exceeded"))),
	} {
		if IsContextOverflow(err) {
			t.Fatal("misclassified overflow", err)
		}
	}
	for _, cause := range []error{errors.New("maximum context length is 8192 tokens"), errors.New("prompt is too long for this model")} {
		if !IsContextOverflow(fmt.Errorf("compaction stopped; original context preserved: %w", cause)) || !IsContextOverflow(errors.Join(cause, errors.New("summary exceeds the replacement budget"))) {
			t.Fatal("wrapped provider overflow not recognized", cause)
		}
	}
	for msg, want := range map[string]int{
		"maximum context length is 262144 tokens":            262144,
		"prompt is too long: 213462 tokens > 200000 maximum": 200000,
		"context size (8192)":                                8192,
		"context window of 32,768 tokens":                    32768,
		"limited to 128000 tokens":                           128000,
		"context length: 512":                                0,
	} {
		if got := ContextWindowFromError(errors.New(msg)); got != want {
			t.Fatalf("%q: %d != %d", msg, got, want)
		}
	}
	if _, ok := CompactSummary(CompactPrefix + "not a real summary"); ok {
		t.Fatal("ordinary user text mistaken for a summary")
	}
	for n, want := range map[int]string{500: "500", 8192: "8k", 1000000: "1M", 1500000: "1.5M"} {
		if formatTokens(n) != want {
			t.Fatal(n)
		}
	}
}

func TestCompactedHistoryFileIsPrivate(t *testing.T) {
	a, _, _ := compactAgent(t, 8192)
	a.SetMessages([]fantasy.Message{fantasy.NewUserMessage("private work")})
	r, err := a.Compact(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(r.HistoryPath)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal(fmt.Sprint("history permissions: ", err))
	}
}

func TestCompactArchivesAttachmentsAcrossRepeatedCompaction(t *testing.T) {
	a, lm, s := compactAgent(t, 32768)
	file := fantasy.FilePart{Filename: "evidence.png", MediaType: "image/png", Data: []byte(strings.Repeat("image bytes", 100000))}
	a.SetMessages([]fantasy.Message{fantasy.NewUserMessage("Inspect this evidence", file)})
	for range 2 {
		_, err := a.Compact(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		parts := a.Messages()[0].Content
		if len(parts) != 1 {
			t.Fatal("old attachment still consumes active context")
		}
		loaded, err := session.Load(s.Cwd, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(loaded.History[0].Content[1], file) {
			t.Fatal("original attachment not archived")
		}
		history := &tools.History{Load: loaded.HistoryReader()}
		result, err := history.Run(t.Context(), json.RawMessage(`{"message":1,"attachment":2}`))
		if err != nil || result.Media == nil || result.Media.MediaType != "image/png" || result.Media.Data == "" {
			t.Fatal("cannot retrieve original attachment after restart", err)
		}
	}
	if len(lm.calls) != 2 {
		t.Fatalf("base64 inflated summary requests: %d", len(lm.calls))
	}
	for _, call := range lm.calls {
		wire, _ := json.Marshal(call.Prompt)
		if len(wire) > 5000 {
			t.Fatal("binary data fed to text summarizer")
		}
	}
}

func TestCompactCannotReplaceWithOversizedFreshPrompt(t *testing.T) {
	a, _, _ := compactAgent(t, 8192)
	before := []fantasy.Message{textMsg(fantasy.MessageRoleUser, 2000), textMsg(fantasy.MessageRoleAssistant, 1000), textMsg(fantasy.MessageRoleUser, 40000)}
	a.SetMessages(before)
	var states []bool
	_, err := a.autoCompact(t.Context(), func(e Event) {
		if c, ok := e.(Compacting); ok {
			states = append(states, c.Active)
		}
	}, 1, "test")
	if err == nil || !reflect.DeepEqual(a.Messages(), before) || !reflect.DeepEqual(states, []bool{true, false}) {
		t.Fatalf("unsafe replacement/lifecycle: %v %v", err, states)
	}
}

func TestSecondOverflowStopsWithoutRepeatedCompaction(t *testing.T) {
	a, lm, _ := compactAgent(t, 8192)
	a.SetMessages([]fantasy.Message{textMsg(fantasy.MessageRoleUser, 1000), textMsg(fantasy.MessageRoleAssistant, 50)})
	lm.respond = func(_ context.Context, _ fantasy.Call, n int) (fantasy.StreamResponse, error) {
		if n == 2 {
			return summaryResponse("S", fantasy.FinishReasonStop), nil
		}
		return nil, errors.New("context length exceeded")
	}
	if err := a.Run(t.Context(), "continue", nil); !IsContextOverflow(err) || len(lm.calls) != 3 {
		t.Fatalf("unbounded recovery: %v %d", err, len(lm.calls))
	}
}

func TestCompactionInstallsItsOwnDeadlines(t *testing.T) {
	a, lm, s := compactAgent(t, 8192)
	a.SetMessages([]fantasy.Message{fantasy.NewUserMessage("work")})
	a.StoreContext = func(ctx context.Context, msgs []fantasy.Message) (string, error) {
		deadline, ok := ctx.Deadline()
		if left := time.Until(deadline); !ok || left < 4*time.Minute || left > 5*time.Minute {
			t.Fatalf("overall deadline: %v %v", ok, left)
		}
		return s.SaveContext(ctx, msgs)
	}
	lm.respond = func(ctx context.Context, _ fantasy.Call, _ int) (fantasy.StreamResponse, error) {
		deadline, ok := ctx.Deadline()
		if left := time.Until(deadline); !ok || left < 4*time.Minute || left > 5*time.Minute {
			t.Fatalf("request deadline: %v %v", ok, left)
		}
		return summaryResponse("S", fantasy.FinishReasonStop), nil
	}
	if _, err := a.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestLearnedContextCanBeReadDuringCompaction(t *testing.T) {
	a, _, _ := compactAgent(t, 8192)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 1000 {
			a.SetContextWindow(8192 + i)
		}
	}()
	for range 1000 {
		_ = a.ContextWindow()
		_ = a.ContextWindowAssumed()
	}
	<-done
	if a.ContextWindow() != 9191 || a.Model.Ref.Model.ContextWindow != 8192 {
		t.Fatal("learned window must not mutate shared provider options")
	}
}

func TestCompactLargeHistoryAndCompleteHandoffUseOneRequest(t *testing.T) {
	a, lm, s := compactAgent(t, 1000000)
	a.System = "NORMAL_AGENT_INSTRUCTIONS_MUST_NOT_RUN_DURING_SUMMARIZATION"
	source := strings.Repeat("User constraints, actions, evidence, follow-up. ", 50000) + "FINAL_EVIDENCE_719"
	a.SetMessages([]fantasy.Message{fantasy.NewUserMessage(source)})
	summary := strings.Repeat("The work still needs verification. ", 280) // 9,800 bytes, below 4,096 estimated tokens
	lm.respond = func(_ context.Context, call fantasy.Call, _ int) (fantasy.StreamResponse, error) {
		wire, _ := json.Marshal(call.Prompt)
		if strings.Contains(string(wire), a.System) || !strings.Contains(string(wire), "FINAL_EVIDENCE_719") || len(call.Tools) != 0 {
			t.Fatal("summary included agent instructions/tools or omitted history")
		}
		return summaryResponse(summary, fantasy.FinishReasonStop), nil
	}
	res, err := a.Compact(t.Context())
	if err != nil || len(lm.calls) != 1 || !strings.Contains(res.Summary, strings.TrimSpace(summary)) {
		t.Fatal("fitting history or handoff unnecessarily rejected/chunked", err, len(lm.calls))
	}
	loaded, err := session.Load(s.Cwd, s.ID)
	if err != nil || loaded.History[0].Content[0].(fantasy.TextPart).Text != source || !reflect.DeepEqual(loaded.Messages, a.Messages()) {
		t.Fatal("compaction lost original or committed inconsistent context", err)
	}
}

func TestCompactRetriesInterruptedStreamWithoutInstallingPartialText(t *testing.T) {
	a, lm, _ := compactAgent(t, 16384)
	a.SetMessages([]fantasy.Message{fantasy.NewUserMessage("Keep the original decision")})
	lm.respond = func(_ context.Context, _ fantasy.Call, n int) (fantasy.StreamResponse, error) {
		if n == 1 {
			return func(yield func(fantasy.StreamPart) bool) {
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, Delta: "PARTIAL_MUST_NOT_SURVIVE"})
				yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeError, Error: io.ErrUnexpectedEOF})
			}, nil
		}
		return summaryResponse("Keep the original decision; verification remains pending.", fantasy.FinishReasonStop), nil
	}
	res, err := a.Compact(t.Context())
	if err != nil || len(lm.calls) != 2 || strings.Contains(res.Summary, "PARTIAL_MUST_NOT_SURVIVE") || !strings.Contains(res.Summary, "verification remains pending") {
		t.Fatal("interrupted summary was not safely retried", err)
	}
}

func TestCompactionAllowsLongActiveStreamsButBoundsStalls(t *testing.T) {
	for _, active := range []bool{true, false} {
		t.Run(fmt.Sprint(active), func(t *testing.T) {
			a, lm, _ := compactAgent(t, 16384)
			before := []fantasy.Message{fantasy.NewUserMessage("Preserve this unfinished task")}
			a.SetMessages(before)
			lm.respond = func(ctx context.Context, _ fantasy.Call, _ int) (fantasy.StreamResponse, error) {
				return func(yield func(fantasy.StreamPart) bool) {
					if !active {
						<-ctx.Done()
						return
					}
					for range 3 {
						select {
						case <-ctx.Done():
							return
						case <-time.After(time.Minute):
							if !yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeTextDelta, Delta: "The task remains unfinished. "}) {
								return
							}
						}
					}
					yield(fantasy.StreamPart{Type: fantasy.StreamPartTypeFinish, FinishReason: fantasy.FinishReasonStop})
				}, nil
			}
			synctest.Test(t, func(t *testing.T) {
				started := time.Now()
				_, err := a.Compact(t.Context())
				if active {
					if err != nil || len(lm.calls) != 1 || time.Since(started) < 3*time.Minute {
						t.Fatal("active stream was cut off or retried", err, len(lm.calls))
					}
				} else if err == nil || len(lm.calls) != 3 || time.Since(started) > 5*time.Minute || !reflect.DeepEqual(a.Messages(), before) {
					t.Fatal("stall was not bounded or damaged context", err, len(lm.calls))
				}
			})
		})
	}
}

func TestCompactLargeToolEvidenceRemainsRetrievable(t *testing.T) {
	a, lm, s := compactAgent(t, 32768)
	a.SetMessages([]fantasy.Message{
		fantasy.NewUserMessage("Check the failing build"),
		{Role: fantasy.MessageRoleAssistant, Content: []fantasy.MessagePart{fantasy.ToolCallPart{ToolCallID: "build", ToolName: "bash", Input: `{"command":"test"}`}}},
		{Role: fantasy.MessageRoleTool, Content: []fantasy.MessagePart{fantasy.ToolResultPart{ToolCallID: "build", Output: fantasy.ToolResultOutputContentText{Text: strings.Repeat("build log\n", 40000) + "MID_LOG_EVIDENCE_719" + strings.Repeat("more log\n", 40000)}}}},
	})
	for range 2 {
		if _, err := a.Compact(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	for _, call := range lm.calls {
		wire, _ := json.Marshal(call.Prompt)
		if len(wire) > 20000 {
			t.Fatal("old bulk tool output was sent to the summarizer")
		}
	}
	history := &tools.History{Load: s.HistoryReader()}
	got, err := history.Run(t.Context(), json.RawMessage(`{"query":"MID_LOG_EVIDENCE_719"}`))
	if err != nil || !strings.Contains(got.Output, "MID_LOG_EVIDENCE_719") {
		t.Fatal("excerpting made original evidence inaccessible", err)
	}
}

func TestSteeringRemainsVerbatimAcrossCompaction(t *testing.T) {
	a, lm, _ := compactAgent(t, 8192)
	// Too large for the ordinary recent-history allowance, but small enough
	// to fit verbatim in the next request with a compacted handoff.
	fresh := "NEW_CONSTRAINT_928: " + strings.Repeat("do not publish; ", 500)
	var pending []fantasy.Message
	a.NextInput = func(_ context.Context, _ []fantasy.Message, _ bool) ([]fantasy.Message, error) {
		out := pending
		pending = nil
		return out, nil
	}
	summarized, continued := false, false
	lm.respond = func(_ context.Context, call fantasy.Call, n int) (fantasy.StreamResponse, error) {
		if n == 1 {
			return summaryResponse(strings.Repeat("older response details ", 2000), fantasy.FinishReasonStop), nil
		}
		if len(call.Prompt) > 0 && call.Prompt[0].Role == fantasy.MessageRoleSystem {
			summarized = true
			wire, _ := json.Marshal(call.Prompt)
			if strings.Contains(string(wire), "NEW_CONSTRAINT_928") {
				t.Fatal("fresh steering was sent to the summarizer instead of preserved")
			}
			return summaryResponse("Older response summarized.", fantasy.FinishReasonStop), nil
		}
		continued = true
		if got := session.UserText(call.Prompt[len(call.Prompt)-1]); got != fresh {
			t.Fatal("fresh steering was changed or lost from the next request")
		}
		return summaryResponse("Following the new constraint.", fantasy.FinishReasonStop), nil
	}
	err := a.Run(t.Context(), "Start the task", func(e Event) {
		if end, ok := e.(TurnEnd); ok && end.Step == 1 {
			pending = []fantasy.Message{fantasy.NewUserMessage(fresh)}
		}
	})
	if err != nil || !summarized || !continued {
		t.Fatalf("err=%v summarized=%v continued=%v", err, summarized, continued)
	}
}
