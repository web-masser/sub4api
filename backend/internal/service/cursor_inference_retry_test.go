package service

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCursorInferenceStatusRecovery(t *testing.T) {
	for _, mode := range []string{"four_frames", "short", "single_key", "both_failed", "too_long", "timer", "rpm", "read_error", "metered", "permission", "unknown_code", "tool", "canceled", "deadline", "write_failed", "normal"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := newTestCursorStore()
				s := &OpenAIGatewayService{cursorKeyStore: store, httpUpstream: cursorMockTransport(nil)}
				a := cursorTestAccount()
				a.Credentials[cursorAPIKeysField] = []any{map[string]any{"key": "alpha"}, map[string]any{"key": "beta"}}
				if mode == "single_key" || mode == "rpm" {
					a.Credentials[cursorAPIKeysField] = []any{map[string]any{"key": "alpha", "requests_per_minute": 1}}
					if mode == "single_key" {
						delete(a.Credentials, cursorAPIKeysField)
					}
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if mode == "deadline" {
					var stop context.CancelFunc
					ctx, stop = context.WithTimeout(ctx, 3*time.Second)
					defer stop()
				}
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequestWithContext(ctx, "POST", "/v1/responses", nil)
				const request = `{"model":"grok-4.6","stream":true,"tools":[{"type":"function","name":"lookup"}],"input":"original question"}`
				var used []string
				result, err := s.forwardCursorWithRunner(ctx, c, a, []byte(request), "", true,
					func(_ context.Context, key string, req cursorcloud.CreateAgentRequest, _ func() error, delta func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
						used = append(used, key)
						require.Len(t, req.Tools, 1)
						require.Contains(t, req.Prompt.Text, "original question")
						if len(used) == 2 && mode != "both_failed" {
							require.NotContains(t, w.Body.String(), "旧")
							answer := "new answer"
							require.NoError(t, delta(cursorincluded.Delta{Text: answer}))
							return cursorcloud.Run{ID: "second", Status: "FINISHED", Result: &answer}, &cursorcloud.Usage{InputTokens: 100, OutputTokens: 7, TotalTokens: 107}, nil
						}
						frames := 4
						if mode != "four_frames" {
							frames = 75
							require.NoError(t, delta(cursorincluded.Delta{Thinking: strings.Repeat("旧", 85)}))
							require.NoError(t, delta(cursorincluded.Delta{Text: strings.Repeat("旧", 32)}))
						}
						code := ""
						run := cursorcloud.Run{ID: "first", Status: "ERROR"}
						var usage *cursorcloud.Usage
						switch mode {
						case "normal":
							answer := strings.Repeat("旧", 32)
							return cursorcloud.Run{ID: "ok", Status: "FINISHED", Result: &answer}, &cursorcloud.Usage{InputTokens: 30, OutputTokens: 2, TotalTokens: 32}, nil
						case "write_failed":
							c.Writer = &cursorFailFlushWriter{c.Writer}
							time.Sleep(3 * time.Second)
							synctest.Wait()
						case "permission":
							code = "permission_denied"
						case "unknown_code":
							code = "private-unknown"
						case "metered":
							usage = &cursorcloud.Usage{InputTokens: 8, OutputTokens: 1, TotalTokens: 9}
						case "tool":
							run.ToolCalls = []cursorcloud.ToolCall{{ID: "only-once", Name: "lookup"}}
						case "too_long":
							require.NoError(t, delta(cursorincluded.Delta{Text: strings.Repeat("a", 500)}))
							require.Contains(t, w.Body.String(), "旧")
						case "timer":
							time.Sleep(4 * time.Second)
							synctest.Wait()
							require.Contains(t, w.Body.String(), "旧")
						case "canceled":
							cancel()
						}
						e := cursorcloud.IncludedStreamFailure(cursorcloud.IncludedStageTerminal, "sdk_status", "ERROR", frames, cursorcloud.ProviderError(200, code, ""))
						if mode == "read_error" {
							e.(*cursorcloud.IncludedError).Failure.ReadFailed = true
						}
						return run, usage, e
					})
				require.Equal(t, 1, strings.Count(w.Body.String(), "event: response.created"))
				starts := 0
				for _, window := range store.windows {
					require.Empty(t, window.Leases)
					starts += len(window.Starts)
				}
				require.Equal(t, len(used), starts)
				switch mode {
				case "normal":
					require.NoError(t, err)
					require.Len(t, used, 1)
					require.Equal(t, 1, strings.Count(w.Body.String(), "event: response.output_text.delta"))
					require.Contains(t, w.Body.String(), strings.Repeat("旧", 32))
					require.Equal(t, 1, strings.Count(w.Body.String(), "event: response.completed"))
					require.Equal(t, "ok", result.RequestID)
				case "four_frames", "short", "single_key":
					require.NoError(t, err)
					require.Len(t, used, 2)
					require.Equal(t, mode == "single_key", used[0] == used[1])
					require.Equal(t, "second", result.RequestID)
					require.Equal(t, 100, result.Usage.InputTokens)
					require.Equal(t, 7, result.Usage.OutputTokens)
					require.NotContains(t, w.Body.String(), "response.failed")
					require.NotContains(t, w.Body.String(), "旧")
					require.Equal(t, 1, strings.Count(w.Body.String(), "event: response.completed"))
					require.Equal(t, 1, strings.Count(w.Body.String(), "event: response.output_text.delta"))
					require.Contains(t, w.Body.String(), `"total_tokens":107`)
					require.Empty(t, c.GetString(OpsUpstreamErrorDetailKey))
				case "both_failed":
					require.Error(t, err)
					require.Len(t, used, 2)
					require.Equal(t, 1, strings.Count(w.Body.String(), "event: response.failed"))
					require.EqualValues(t, 2, gjson.Get(c.GetString(OpsUpstreamErrorDetailKey), "inference_attempts").Int())
				default:
					require.Error(t, err)
					require.Len(t, used, 1)
					require.NotContains(t, w.Body.String(), "response.completed")
					if mode == "write_failed" || mode == "canceled" {
						require.NotContains(t, w.Body.String(), "response.failed")
					}
					if mode == "metered" {
						require.Equal(t, "first", result.RequestID)
						require.Equal(t, 8, result.Usage.InputTokens)
					}
				}
			})
		})
	}
}

func TestCursorInferenceStatusExcludesToolContinuation(t *testing.T) {
	s := &OpenAIGatewayService{cache: &cursorReplayStore{}, cursorKeyStore: newTestCursorStore(), httpUpstream: cursorMockTransport(nil)}
	sends := 0
	reply := cursorReplayPost(t.Context(), s, cursorTestAccount(), 71, cursorReplayBody,
		func(_ context.Context, _ string, req cursorcloud.CreateAgentRequest, _ func() error, _ func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
			sends++
			require.Len(t, req.ToolOutputs, 1)
			return cursorcloud.Run{Status: "ERROR"}, nil, cursorcloud.IncludedStreamFailure(
				cursorcloud.IncludedStageTerminal, "sdk_status", "ERROR", 4, cursorcloud.ProviderError(200, "", ""))
		})
	require.Error(t, reply.err)
	require.Equal(t, 1, sends)
	require.Equal(t, 1, strings.Count(reply.w.Body.String(), "event: response.failed"))
}
