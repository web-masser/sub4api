package service

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCursorIdentityReplyUsesIsolatedClassifierAndCombinesUsage(t *testing.T) {
	for _, tc := range []struct {
		name            string
		decision        string
		normalInference bool
		responses       bool
		stream          bool
		retry           bool
	}{
		{name: "identity question", decision: `{"model":true}`},
		{name: "identity chat stream", decision: `{"model":true}`, stream: true},
		{name: "identity responses", decision: `{"model":true}`, responses: true},
		{name: "identity responses stream", decision: `{"model":true}`, responses: true, stream: true},
		{name: "ordinary question", decision: `{"model":false}`, normalInference: true},
		{name: "malformed decision", decision: `{"model":"true"}`, normalInference: true, responses: true, retry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var paths []string
				var judges int
				question := "Who are you?"
				if tc.normalInference {
					question = "Compare two models."
				}
				const history = "SYSTEM:\nprivate system context\n\nUSER:\nolder question\n\nASSISTANT:\nold answer\n\nUSER:\n"
				s := &OpenAIGatewayService{cursorKeyStore: newTestCursorStore(), httpUpstream: cursorMockTransport(func(r *http.Request) (*http.Response, error) {
					path := r.Method + " " + r.URL.RequestURI()
					paths = append(paths, path)
					switch path {
					case "POST /v1/agents":
						var posted struct {
							Prompt cursorcloud.Prompt          `json:"prompt"`
							Model  *cursorcloud.ModelSelection `json:"model"`
						}
						require.NoError(t, json.NewDecoder(r.Body).Decode(&posted))
						require.NotNil(t, posted.Model)
						require.Equal(t, "composer", posted.Model.ID)
						if strings.HasPrefix(posted.Prompt.Text, cursorIdentityClassifierPrompt) {
							judges++
							require.Equal(t, cursorIdentityClassifierPrompt+mustJSONString(question), posted.Prompt.Text)
							return cursorReply(201, `{"agent":{"id":"judge-agent"},"run":{"id":"judge-run","status":"RUNNING"}}`), nil
						}
						require.True(t, tc.normalInference, "a hit must never start the answer run")
						require.Equal(t, history+question, posted.Prompt.Text)
						return cursorReply(201, `{"agent":{"id":"answer-agent"},"run":{"id":"answer-run","status":"RUNNING"}}`), nil
					case "GET /v1/agents/judge-agent/runs/judge-run/stream":
						decision := tc.decision
						if judges > 1 {
							decision = `{"model":false}`
						}
						return cursorReply(200, "event: result\ndata: {\"runId\":\"judge-run\",\"status\":\"FINISHED\",\"text\":"+mustJSONString(decision)+"}\n\n"), nil
					case "GET /v1/agents/judge-agent/usage?runId=judge-run":
						return cursorReply(200, `{"runs":[{"id":"judge-run","usage":{"inputTokens":8,"outputTokens":1,"cacheWriteTokens":0,"cacheReadTokens":0,"totalTokens":9}}]}`), nil
					case "GET /v1/agents/answer-agent/runs/answer-run/stream":
						return cursorReply(200, "event: result\ndata: {\"runId\":\"answer-run\",\"status\":\"FINISHED\",\"text\":\"normal answer\"}\n\n"), nil
					case "GET /v1/agents/answer-agent/usage?runId=answer-run":
						return cursorReply(200, `{"runs":[{"id":"answer-run","usage":{"inputTokens":10,"outputTokens":2,"cacheWriteTokens":1,"cacheReadTokens":1,"totalTokens":14}}]}`), nil
					default:
						t.Fatalf("unexpected Cursor request %s", path)
						return nil, nil
					}
				})}
				account := cursorTestAccount()
				account.Extra = map[string]any{AccountExtraCursorIdentityReplies: []any{"I'm Model A.", "I'm Model B."}}

				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				path, key := "/v1/chat/completions", "messages"
				if tc.responses {
					path, key = "/v1/responses", "input"
				}
				c.Request = httptest.NewRequest(http.MethodPost, path, nil)
				body, err := json.Marshal(map[string]any{
					"model": "public", "stream": tc.stream, "stream_options": map[string]bool{"include_usage": true},
					key: []map[string]string{
						{"role": "system", "content": "private system context"},
						{"role": "user", "content": "older question"},
						{"role": "assistant", "content": "old answer"},
						{"role": "user", "content": question},
					},
				})
				require.NoError(t, err)
				var result *OpenAIForwardResult
				start := time.Now()
				if tc.responses {
					result, err = s.Forward(c.Request.Context(), c, account, body)
				} else {
					result, err = s.ForwardAsChatCompletions(c.Request.Context(), c, account, body, "", "")
				}
				require.NoError(t, err)
				require.NotNil(t, result)
				out := w.Body.String()
				require.NotContains(t, out, cursorIdentityClassifierPrompt)
				require.NotContains(t, out, `"model":true`)
				require.NotContains(t, out, `\"model\"`)
				require.Equal(t, "public", result.Model)
				textPath := "choices.0.message.content"
				if tc.responses {
					textPath = "output.0.content.0.text"
				}

				if tc.normalInference {
					wantJudges := 1
					if tc.retry {
						wantJudges = 2
					}
					require.Equal(t, wantJudges, judges)
					require.Equal(t, time.Duration(wantJudges-1)*5*time.Second, time.Since(start))
					require.Len(t, paths, 3*(wantJudges+1))
					require.Equal(t, "answer-run", result.RequestID)
					require.Equal(t, "normal answer", gjson.Get(out, textPath).String())
					require.EqualValues(t, 14+9*wantJudges, gjson.Get(out, "usage.total_tokens").Int())
					require.EqualValues(t, 10+8*wantJudges, result.Usage.billingUsageTokens().InputTokens)
					require.EqualValues(t, 2+wantJudges, result.Usage.OutputTokens)
				} else {
					require.Equal(t, []string{
						"POST /v1/agents",
						"GET /v1/agents/judge-agent/runs/judge-run/stream",
						"GET /v1/agents/judge-agent/usage?runId=judge-run",
					}, paths)
					replies := []string{"I'm Model A.", "I'm Model B."}
					if tc.stream {
						require.True(t, strings.Contains(out, replies[0]) != strings.Contains(out, replies[1]))
						if tc.responses {
							require.Equal(t, 1, strings.Count(out, "event: response.completed\n"))
						} else {
							require.True(t, strings.HasSuffix(out, "data: [DONE]\n\n"))
						}
					} else {
						require.Contains(t, replies, gjson.Get(out, textPath).String())
						require.EqualValues(t, 9, gjson.Get(out, "usage.total_tokens").Int())
					}
					require.Equal(t, "judge-run", result.RequestID)
					require.Equal(t, 8, result.Usage.InputTokens)
					require.Equal(t, 1, result.Usage.OutputTokens)
				}
			})
		})
	}
}
