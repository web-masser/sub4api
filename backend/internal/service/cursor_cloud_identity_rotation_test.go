package service

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCursorIdentityCloudRotatesKeyBeforeAnswer(t *testing.T) {
	for _, failure := range []string{"timeout", "unauthorized"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := newTestCursorStore()
				account := cursorTestAccount()
				account.Credentials[cursorAPIKeysField] = []any{map[string]any{"key": "one"}, map[string]any{"key": "two"}}
				account.Extra = map[string]any{AccountExtraCursorIdentityReplies: []string{"identity reply"}}
				type call struct {
					key, prompt string
					at          time.Duration
				}
				start := time.Now()
				var mu sync.Mutex
				var posts []call
				s := &OpenAIGatewayService{cursorKeyStore: store, httpUpstream: cursorMockTransport(func(r *http.Request) (*http.Response, error) {
					switch r.Method + " " + r.URL.RequestURI() {
					case "POST /v1/agents":
						key, _, _ := r.BasicAuth()
						body, err := io.ReadAll(r.Body)
						if err != nil {
							return nil, err
						}
						mu.Lock()
						posts = append(posts, call{key, gjson.GetBytes(body, "prompt.text").String(), time.Since(start)})
						n := len(posts)
						mu.Unlock()
						switch n {
						case 1:
							if failure == "unauthorized" {
								return cursorReply(401, `{"error":{"code":"invalid_api_key"}}`), nil
							}
							<-r.Context().Done()
							return nil, r.Context().Err()
						case 2:
							return cursorReply(201, `{"agent":{"id":"j"},"run":{"id":"judge","status":"FINISHED","result":"{\"model\":false}"}}`), nil
						case 3:
							return cursorReply(201, `{"agent":{"id":"a"},"run":{"id":"answer","status":"FINISHED","result":"ordinary reply"}}`), nil
						}
					case "GET /v1/agents/j/usage?runId=judge":
						return cursorReply(200, `{"runs":[{"id":"judge","usage":{"inputTokens":5,"outputTokens":1,"cacheReadTokens":0,"cacheWriteTokens":0,"totalTokens":6}}]}`), nil
					case "GET /v1/agents/a/usage?runId=answer":
						return cursorReply(200, `{"runs":[{"id":"answer","usage":{"inputTokens":8,"outputTokens":2,"cacheReadTokens":0,"cacheWriteTokens":0,"totalTokens":10}}]}`), nil
					}
					t.Errorf("unexpected Cursor request %s %s", r.Method, r.URL.RequestURI())
					return cursorReply(400, `{}`), nil
				})}
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
				body := []byte(`{"model":"public","messages":[{"role":"user","content":"hello"}]}`)
				result, err := s.ForwardAsChatCompletions(c.Request.Context(), c, account, body, "", "")
				require.NoError(t, err)
				synctest.Wait()
				require.Len(t, posts, 3)
				require.NotEqual(t, posts[0].key, posts[1].key)
				judge := cursorIdentityClassifierPrompt + mustJSONString("hello")
				require.Equal(t, call{posts[0].key, judge, 0}, posts[0])
				require.Equal(t, call{posts[1].key, judge, 5 * time.Second}, posts[1])
				require.Equal(t, call{posts[1].key, "USER:\nhello", 5 * time.Second}, posts[2])
				require.Equal(t, "ordinary reply", gjson.Get(w.Body.String(), "choices.0.message.content").String())
				require.EqualValues(t, 16, gjson.Get(w.Body.String(), "usage.total_tokens").Int())
				require.NotNil(t, result)
				require.Equal(t, "answer", result.RequestID)
				require.Equal(t, 13, result.Usage.InputTokens)
				require.Equal(t, 3, result.Usage.OutputTokens)
				require.Len(t, store.windows, 2)
				for _, window := range store.windows {
					require.Len(t, window.Starts, 1)
					require.Empty(t, window.Leases)
				}
			})
		})
	}
}
