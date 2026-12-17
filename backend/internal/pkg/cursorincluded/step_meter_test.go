package cursorincluded

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCursorIncludedCompletedUsageFallback(t *testing.T) {
	const step = `{"interactionUpdate":{"type":"model-call-completed","update":{"modelCallId":"first","usage":{"inputTokens":10,"cacheReadTokens":4,"outputTokens":2}}}}`
	const final = `{"result":{"runId":"test","status":"FINISHED","text":"done"}}`
	const failed = `{"result":{"runId":"test","status":"ERROR","errorCode":"internal"}}`
	for _, tc := range []struct {
		name   string
		frames []string
		tokens int
		fail   bool
	}{
		{"without_summary", []string{step, final}, 12, false},
		{"zero_summary_after_step", []string{step, `{"result":{"status":"FINISHED","text":"done","usage":{"inputTokens":0,"outputTokens":0}}}`}, 12, false},
		{"zero_summary_after_usage", []string{`{"sdkMessage":{"type":"usage","message":{"inputTokens":10,"cacheReadTokens":4,"outputTokens":2}}}`, `{"result":{"status":"FINISHED","text":"done","usage":{"inputTokens":0,"outputTokens":0}}}`}, 12, false},
		{"summary_without_total", []string{`{"result":{"status":"FINISHED","text":"done","usage":{"inputTokens":10,"cacheReadTokens":4,"outputTokens":2}}}`}, 12, false},
		{"invalid_total", []string{`{"result":{"status":"FINISHED","text":"done","usage":{"inputTokens":10,"outputTokens":2,"totalTokens":1}}}`}, 0, true},
		{"duplicate_step", []string{step, step, final}, 12, false},
		{"two_steps", []string{step, strings.Replace(step, "first", "second", 1), final}, 24, false},
		{"error_after_step", []string{step, failed}, 12, true},
		{"summary_wins", []string{step, `{"result":{"runId":"test","status":"FINISHED","text":"done","usage":{"inputTokens":16,"outputTokens":2,"totalTokens":18}}}`}, 18, false},
		{"missing", []string{final}, 0, true},
		{"malformed", []string{strings.Replace(step, `"outputTokens":2`, `"outputTokens":"?"`, 1), final}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ep := bridgeEndpoint{url: "http://bridge.invalid", http: &http.Client{Transport: cursorTurnTransport(func(req *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch {
				case strings.HasSuffix(req.URL.Path, "/CreateAgent"):
					w.WriteString(`{"agentId":"step-test"}`)
				case strings.HasSuffix(req.URL.Path, "/Send"):
					for _, frame := range tc.frames {
						writeFrame(w, 0, []byte(frame))
					}
					writeFrame(w, 2, []byte(`{}`))
				default:
					w.WriteString(`{}`)
				}
				return w.Result(), nil
			})}}
			req := cursorcloud.CreateAgentRequest{Model: &cursorcloud.ModelSelection{ID: "grok-4.6"}, Prompt: cursorcloud.Prompt{Text: "question"}}
			for _, withTools := range []bool{false, true} {
				if withTools {
					req.Tools = []cursorcloud.ClientTool{{Name: "lookup"}}
				}
				_, usage, err := runAt(t.Context(), ep, "original", req, nil, nil)
				require.Equal(t, tc.fail, err != nil, "tools=%v: %v", withTools, err)
				if tc.tokens == 0 {
					require.Nil(t, usage)
					continue
				}
				require.NotNil(t, usage)
				require.Equal(t, tc.tokens, usage.TotalTokens)
				if tc.tokens == 12 {
					require.Equal(t, 6, usage.InputTokens)
					require.Equal(t, 4, usage.CacheReadTokens)
				}
			}
		})
	}
}

func TestCursorIncludedFirstStepWindow(t *testing.T) {
	for _, mode := range []string{"late", "absent", "cancel", "summary", "stale_summary"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				r := &toolRun{ctx: ctx, cancel: cancel, events: make(chan turnEvent, 2), firstStep: make(chan struct{})}
				id := clientCallPrefix + processInstanceTag + "_meter"
				req := cursorcloud.CreateAgentRequest{Prompt: cursorcloud.Prompt{Text: "question"}}
				r.events <- turnEvent{call: &clientCall{wire: cursorcloud.ToolCall{ID: id, Name: "lookup", Arguments: "{}"}, reply: make(chan string, 1)}}
				defer func() {
					issuedCalls.Lock()
					defer issuedCalls.Unlock()
					if b := issuedCalls.byID[id]; b != nil {
						b.removeLocked()
					}
				}()
				var steps completedSteps
				frame := gjson.Parse(`{"modelCallId":"a","usage":{"inputTokens":10,"cacheReadTokens":4,"outputTokens":2}}`)
				const delay = 35 * time.Millisecond
				request, disconnect := context.WithCancel(ctx)
				defer disconnect()
				go func() {
					time.Sleep(delay)
					switch mode {
					case "cancel":
						disconnect()
					case "absent":
					default:
						r.addStepUsage(steps.accept(frame))
					}
				}()
				start := time.Now()
				first, usage, err := r.next(request, req, nil, nil)
				if mode == "cancel" {
					require.ErrorIs(t, err, context.Canceled)
					require.Equal(t, delay, time.Since(start))
					require.Empty(t, first.ToolCalls)
					return
				}
				require.NoError(t, err)
				require.Len(t, first.ToolCalls, 1)
				req.ToolOutputs = map[string]string{id: "ok"}
				req.Prompt.Text += "\n\nresult"
				resumed, err := resumeToolRound(r.owner, r.profile, req)
				require.NoError(t, err)
				require.Same(t, r, resumed)
				if mode == "absent" {
					require.Nil(t, usage)
					require.Equal(t, firstStepGrace, time.Since(start))
					r.events <- turnEvent{call: &clientCall{wire: first.ToolCalls[0]}}
					_, usage, err = r.next(ctx, req, nil, nil)
					require.NoError(t, err)
					require.Nil(t, usage)
					require.Equal(t, firstStepGrace, time.Since(start), "queued callbacks must not wait")
					return
				}
				require.Equal(t, delay, time.Since(start))
				require.NotNil(t, usage)
				require.Equal(t, 12, usage.TotalTokens)
				require.Equal(t, 4, usage.CacheReadTokens)
				require.Nil(t, steps.accept(frame), "a duplicate after resume is not new usage")
				b := steps.accept(gjson.Parse(`{"modelCallId":"b","usage":{"inputTokens":7,"outputTokens":1}}`))
				r.addStepUsage(b)
				total := &steps.total
				switch mode {
				case "summary":
					total = &cursorcloud.Usage{InputTokens: 13, CacheReadTokens: 4, OutputTokens: 3, TotalTokens: 20}
				case "stale_summary":
					total = &cursorcloud.Usage{InputTokens: 2, TotalTokens: 2}
				}
				r.events <- turnEvent{end: &turnResult{usage: total}}
				_, last, err := r.next(ctx, req, nil, nil)
				require.NoError(t, err)
				require.NotNil(t, last)
				require.Equal(t, 8, last.TotalTokens)
				require.Zero(t, last.CacheReadTokens)
				require.Equal(t, 20, last.TotalTokens+usage.TotalTokens)
			})
		})
	}
}

func TestCursorIncludedDisconnectReturnsOnlyUnreportedStep(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := &toolRun{ctx: ctx, cancel: cancel, events: make(chan turnEvent, 1)}
	r.metered = cursorcloud.Usage{InputTokens: 10, OutputTokens: 2, TotalTokens: 12}
	r.addStepUsage(&cursorcloud.Usage{InputTokens: 3, OutputTokens: 1, TotalTokens: 4})
	r.events <- turnEvent{delta: Delta{Text: "partial"}}
	writeErr := errors.New("client closed")
	_, usage, err := r.next(t.Context(), cursorcloud.CreateAgentRequest{}, nil, func(Delta) error { return writeErr })
	require.ErrorIs(t, err, writeErr)
	require.NotNil(t, usage)
	require.Equal(t, 4, usage.TotalTokens)
	require.Nil(t, r.takeStepUsage())
}
