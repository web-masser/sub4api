package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/MACOS-DO/sub4api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type cursorMockTransport func(*http.Request) (*http.Response, error)

func (m cursorMockTransport) Do(r *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return m(r)
}
func (m cursorMockTransport) DoWithTLS(r *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return m(r)
}
func cursorReply(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}
func cursorTestAccount() *Account {
	return &Account{ID: 15, Platform: PlatformCursor, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "only-upstream", "model_mapping": map[string]any{"public": "composer"}}}
}

func TestCursorCloudOpenAIForward(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		stream, responses, includeUsage bool
	}{{"chat", false, false, false}, {"chat SSE", true, false, true}, {"chat SSE without usage", true, false, false}, {"responses", false, true, false}, {"responses SSE", true, true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			var paths []string
			s := &OpenAIGatewayService{cursorKeyStore: newTestCursorStore(), httpUpstream: cursorMockTransport(func(r *http.Request) (*http.Response, error) {
				paths = append(paths, r.Method+" "+r.URL.RequestURI())
				k, p, ok := r.BasicAuth()
				require.True(t, ok)
				require.Equal(t, "only-upstream", k)
				require.Empty(t, p)
				require.Empty(t, r.Header.Get("Cookie"))
				require.Equal(t, "https", r.URL.Scheme)
				require.Equal(t, "api.cursor.com", r.URL.Host)
				require.True(t, HTTPUpstreamRedirectsDisabled(r.Context()), "Cursor credentials must not follow redirects")
				switch r.URL.Path {
				case "/v1/agents":
					b, err := io.ReadAll(r.Body)
					require.NoError(t, err)
					require.JSONEq(t, `{"prompt":{"text":"USER:\nhello"},"model":{"id":"composer"}}`, string(b))
					return cursorReply(201, `{"agent":{"id":"a"},"run":{"id":"r","status":"RUNNING"}}`), nil
				case "/v1/agents/a/runs/r/stream":
					return cursorReply(200, "event: assistant\ndata: {\"text\":\"intermediate working note\"}\n\nevent: result\ndata: {\"runId\":\"r\",\"status\":\"FINISHED\",\"text\":\"real reply\"}\n\n"), nil
				case "/v1/agents/a/usage":
					return cursorReply(200, `{"totalUsage":{"inputTokens":999,"cacheWriteTokens":999,"cacheReadTokens":999,"outputTokens":999,"totalTokens":3996},"runs":[{"id":"r","usage":{"inputTokens":5,"cacheWriteTokens":3,"cacheReadTokens":7,"outputTokens":4,"totalTokens":19}}]}`), nil
				default:
					t.Fatalf("unexpected path %s", r.URL)
					return nil, nil
				}
			})}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			path := "/v1/chat/completions"
			req := map[string]any{"model": "public", "stream": tc.stream, "temperature": 0.2}
			if tc.responses {
				path = "/v1/responses"
				req["input"] = "hello"
				req["max_output_tokens"] = 256
			} else {
				req["messages"] = []map[string]string{{"role": "user", "content": "hello"}}
				req["max_tokens"] = 10
				if tc.includeUsage {
					req["stream_options"] = map[string]bool{"include_usage": true}
				}
			}
			c.Request = httptest.NewRequest(http.MethodPost, path, nil)
			c.Request.Header.Set("Authorization", "Bearer private-gateway-key")
			c.Request.Header.Set("Cookie", "session=client-only")
			body, _ := json.Marshal(req)
			var result *OpenAIForwardResult
			var err error
			if tc.responses {
				result, err = s.Forward(c.Request.Context(), c, cursorTestAccount(), body)
			} else {
				result, err = s.ForwardAsChatCompletions(c.Request.Context(), c, cursorTestAccount(), body, "", "")
			}
			require.NoError(t, err)
			require.Equal(t, []string{"POST /v1/agents", "GET /v1/agents/a/runs/r/stream", "GET /v1/agents/a/usage?runId=r"}, paths)
			require.Equal(t, "/v1/agents", result.UpstreamEndpoint)
			require.Equal(t, "composer", result.BillingModel)
			require.Equal(t, 5, result.Usage.billingUsageTokens().InputTokens)
			require.Equal(t, 7, result.Usage.CacheReadInputTokens)
			require.Equal(t, 3, result.Usage.CacheCreationInputTokens)
			out := w.Body.String()
			require.NotContains(t, out, "working note")
			require.NotContains(t, out, "only-upstream")
			require.NotContains(t, out, "private-gateway-key")
			require.Contains(t, out, "real reply")
			require.Equal(t, 200, w.Code)
			if tc.stream {
				require.Contains(t, w.Header().Get("Content-Type"), "text/event-stream")
				if tc.responses {
					require.Contains(t, out, "event: response.output_text.delta")
					require.Equal(t, 1, strings.Count(out, "event: response.completed\n"))
					_, final, ok := strings.Cut(out, "event: response.completed\ndata: ")
					require.True(t, ok)
					require.Equal(t, result.ResponseID, gjson.Get(final, "response.id").String())
					require.Equal(t, int64(19), gjson.Get(final, "response.usage.total_tokens").Int())
					require.NotContains(t, out, "[DONE]")
				} else {
					require.Contains(t, out, `"object":"chat.completion.chunk"`)
					if tc.includeUsage {
						require.Contains(t, out, `"usage":null`)
						require.Contains(t, out, `"choices":[]`)
					} else {
						require.NotContains(t, out, `"usage":`)
					}
					require.True(t, strings.HasSuffix(out, "data: [DONE]\n\n"))
				}
			} else {
				require.Contains(t, w.Header().Get("Content-Type"), "application/json")
				require.Equal(t, result.ResponseID, gjson.Get(out, "id").String())
				require.Equal(t, "public", gjson.Get(out, "model").String())
				if tc.responses {
					require.Equal(t, "completed", gjson.Get(out, "status").String())
					require.Equal(t, "real reply", gjson.Get(out, "output.0.content.0.text").String())
					require.Equal(t, int64(15), gjson.Get(out, "usage.input_tokens").Int())
					require.Equal(t, int64(4), gjson.Get(out, "usage.output_tokens").Int())
					require.Equal(t, int64(7), gjson.Get(out, "usage.input_tokens_details.cached_tokens").Int())
				} else {
					require.Equal(t, "chat.completion", gjson.Get(out, "object").String())
					require.Equal(t, "real reply", gjson.Get(out, "choices.0.message.content").String())
					require.Equal(t, int64(19), gjson.Get(out, "usage.total_tokens").Int())
				}
			}
		})
	}
}

func TestCursorCloudErrorBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, extra, terminal string
		usageError            bool
		want                  int
	}{{"tools", `,"tools":[{"type":"function"}]`, "", false, 400}, {"failed", "", "ERROR", false, 502}, {"no usage", "", "FINISHED", true, 502}, {"ambiguous POST", "", "", false, 502}} {
		t.Run(tc.name, func(t *testing.T) {
			posts := 0
			s := &OpenAIGatewayService{cursorKeyStore: newTestCursorStore(), httpUpstream: cursorMockTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method == "POST" {
					posts++
					if tc.terminal == "" {
						return nil, errors.New("network failure containing a sensitive value")
					}
					return cursorReply(200, `{"agent":{"id":"a"},"run":{"id":"r","status":"`+tc.terminal+`","result":"body"}}`), nil
				}
				if tc.usageError {
					return cursorReply(403, "sensitive value"), nil
				}
				return cursorReply(200, `{"totalUsage":{"inputTokens":1,"outputTokens":1,"cacheReadTokens":0,"cacheWriteTokens":0,"totalTokens":2}}`), nil
			})}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
			result, err := s.Forward(context.Background(), c, cursorTestAccount(), []byte(`{"model":"public","input":"hello"`+tc.extra+`}`))
			require.Error(t, err)
			require.Nil(t, result, "no exact run usage was supplied in this case")
			var failover *UpstreamFailoverError
			require.False(t, errors.As(err, &failover))
			require.Equal(t, tc.want, w.Code)
			require.Equal(t, "false", w.Header().Get("X-Should-Retry"))
			require.NotEmpty(t, gjson.Get(w.Body.String(), "error.message").String())
			require.NotContains(t, w.Body.String(), "sensitive value")
			if tc.want == 400 {
				require.Zero(t, posts)
			} else {
				require.Equal(t, 1, posts)
			}
		})
	}
}

type cursorFailFlushWriter struct{ gin.ResponseWriter }

func (*cursorFailFlushWriter) FlushError() error { return io.ErrClosedPipe }

func TestCursorCloudSettlesOnlyKnownRunUsage(t *testing.T) {
	const metered = `{"runs":[{"id":"r","usage":{"inputTokens":2,"outputTokens":3,"cacheReadTokens":4,"cacheWriteTokens":1,"totalTokens":10}}]}`
	for _, tc := range []struct {
		name, phase, usage string
		bill, gone         bool
	}{
		{"first SSE write failed", "write", metered, true, true},
		{"first SSE flush failed", "flush", metered, true, true},
		{"disconnected during wait", "disconnect", metered, true, true},
		{"stream access denied", "upstream", metered, true, false},
		{"terminal failure with usage", "terminal", metered, true, false},
		{"terminal failure with explicit zeros", "terminal", `{"runs":[{"id":"r","usage":{"inputTokens":0,"outputTokens":0,"cacheReadTokens":0,"cacheWriteTokens":0,"totalTokens":0}}]}`, true, false},
		{"terminal failure without usage", "terminal", `{"runs":[{"id":"r","usage":{}}]}`, false, false},
		{"finished text without verified usage", "unmetered", `{"runs":[]}`, false, false},
		{"another run's usage", "terminal", strings.Replace(metered, `"id":"r"`, `"id":"other"`, 1), false, false},
	} {
		for _, protocol := range []string{"chat", "responses"} {
			t.Run(tc.name+"/"+protocol, func(t *testing.T) {
				ctx, disconnect := context.WithCancel(context.Background())
				defer disconnect()
				var calls []string
				s := &OpenAIGatewayService{cursorKeyStore: newTestCursorStore(), httpUpstream: cursorMockTransport(func(req *http.Request) (*http.Response, error) {
					path := req.Method + " " + req.URL.RequestURI()
					calls = append(calls, path)
					require.NoError(t, req.Context().Err())
					switch path {
					case "POST /v1/agents":
						return cursorReply(201, `{"agent":{"id":"a"},"run":{"id":"r","status":"RUNNING"}}`), nil
					case "GET /v1/agents/a/runs/r/stream":
						switch tc.phase {
						case "disconnect":
							disconnect()
							return nil, req.Context().Err()
						case "upstream":
							return cursorReply(403, "private error"), nil
						case "unmetered":
							return cursorReply(200, "event: result\ndata: {\"runId\":\"r\",\"status\":\"FINISHED\",\"text\":\"unmetered reply\"}\n\n"), nil
						default:
							return cursorReply(200, "event: result\ndata: {\"runId\":\"r\",\"status\":\"ERROR\",\"text\":\"private failure\"}\n\n"), nil
						}
					case "POST /v1/agents/a/runs/r/cancel":
						_, bounded := req.Context().Deadline()
						require.True(t, bounded)
						if tc.phase == "upstream" {
							return cursorReply(503, ""), nil // cancellation failure must not skip the usage read
						}
						return cursorReply(202, ""), nil
					case "GET /v1/agents/a/usage?runId=r":
						_, bounded := req.Context().Deadline()
						require.True(t, bounded)
						return cursorReply(200, tc.usage), nil
					default:
						t.Fatalf("unexpected request: %s", path)
						return nil, nil
					}
				})}
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				if tc.phase == "write" {
					c.Writer = &failWriteResponseWriter{ResponseWriter: c.Writer}
				} else if tc.phase == "flush" {
					c.Writer = &cursorFailFlushWriter{c.Writer}
				}
				var result *OpenAIForwardResult
				var err error
				if protocol == "responses" {
					c.Request = httptest.NewRequestWithContext(ctx, "POST", "/v1/responses", nil)
					result, err = s.Forward(ctx, c, cursorTestAccount(), []byte(`{"model":"public","input":"hi","stream":true}`))
				} else {
					c.Request = httptest.NewRequestWithContext(ctx, "POST", "/v1/chat/completions", nil)
					result, err = s.ForwardAsChatCompletions(ctx, c, cursorTestAccount(), []byte(`{"model":"public","messages":[{"role":"user","content":"hi"}],"stream":true}`), "", "")
				}
				require.Error(t, err)
				var retry *UpstreamFailoverError
				require.False(t, errors.As(err, &retry))
				want := []string{"POST /v1/agents"}
				if tc.phase != "write" && tc.phase != "flush" {
					want = append(want, "GET /v1/agents/a/runs/r/stream")
				}
				if tc.phase != "terminal" && tc.phase != "unmetered" {
					want = append(want, "POST /v1/agents/a/runs/r/cancel")
				}
				require.Equal(t, append(want, "GET /v1/agents/a/usage?runId=r"), calls)
				if tc.bill {
					require.NotNil(t, result)
					require.Equal(t, "r", result.RequestID)
					require.Equal(t, tc.gone, result.ClientDisconnect)
					if tc.usage == metered {
						require.Equal(t, 7, result.Usage.InputTokens)
						require.Equal(t, 3, result.Usage.OutputTokens)
					} else {
						require.Zero(t, result.Usage)
					}
				} else {
					require.Nil(t, result)
					require.ErrorContains(t, err, "agent a, run r")
				}
				out := w.Body.String()
				require.NotContains(t, out, "agent a, run r")
				require.NotContains(t, out, "private failure")
				require.NotContains(t, out, "unmetered reply")
				require.NotContains(t, out, "event: response.output_text.delta")
				require.NotContains(t, out, "response.completed")
				require.NotContains(t, out, `"finish_reason":"stop"`)
				if tc.gone {
					require.NotContains(t, out, "upstream_error")
				} else if protocol == "responses" {
					_, failed, ok := strings.Cut(out, "event: response.failed\ndata: ")
					require.True(t, ok)
					require.Equal(t, "failed", gjson.Get(failed, "response.status").String())
					require.Equal(t, "upstream_error", gjson.Get(failed, "response.error.code").String())
					require.NotContains(t, failed, `"type":"output_text"`)
				} else {
					require.Contains(t, out, `"error":`)
				}
			})
		}
	}
}

func TestCursorCloudCatalogAndCredentialBoundary(t *testing.T) {
	a := cursorTestAccount()
	transport := cursorMockTransport(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "GET", r.Method)
		require.Equal(t, "/v1/models", r.URL.Path)
		require.True(t, HTTPUpstreamRedirectsDisabled(r.Context()))
		return cursorReply(200, `{"items":[{"id":"composer","aliases":["composer-latest","composer"]}]}`), nil
	})
	s := &AccountTestService{httpUpstream: transport, cfg: &config.Config{}}
	catalog, err := s.SyncUpstreamModelCatalog(context.Background(), a)
	require.NoError(t, err)
	require.Equal(t, []string{"composer", "composer-latest"}, catalog.Models)
	require.Equal(t, PlatformCursor, NormalizeOpenAICompatiblePlatform(PlatformCursor), "scheduler must not fall back to OpenAI accounts")
	require.True(t, a.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityChatCompletions))
	require.True(t, a.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityResponses))
	require.False(t, a.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityEmbeddings))
	require.False(t, a.SupportsOpenAIEndpointCapability(OpenAIEndpointCapability("unknown")), "new endpoint capabilities must be opt-in")
	require.True(t, shouldEstimateOpenAIInputTokensLocally(a), "token estimates must not start a Cursor run")
	token, _, tokenErr := (&OpenAIGatewayService{}).GetAccessToken(context.Background(), a)
	require.ErrorIs(t, tokenErr, errCursorBearerUnsupported, "a native Cursor key must never be available to generic Bearer-auth forwarders")
	require.Empty(t, token)
	openAIAccount := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "ordinary-openai-key"}}
	token, _, tokenErr = (&OpenAIGatewayService{}).GetAccessToken(context.Background(), openAIAccount)
	require.NoError(t, tokenErr)
	require.Equal(t, "ordinary-openai-key", token)
	a.Type = AccountTypeOAuth
	require.False(t, a.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityChatCompletions))
	require.Empty(t, a.CursorPublicModelIDs(), "OAuth accounts must not advertise Cursor models")
	_, err = s.SyncUpstreamModelCatalog(context.Background(), a)
	require.Error(t, err)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	res, err := (&OpenAIGatewayService{httpUpstream: transport}).Forward(c.Request.Context(), c, a, []byte(`{"model":"public","input":"hi"}`))
	require.Error(t, err)
	require.Nil(t, res, "an OAuth account cannot start a Cursor run")
	require.Equal(t, http.StatusBadGateway, c.Writer.Status())
	require.Error(t, validateCursorAccount(PlatformCursor, AccountTypeAPIKey, map[string]any{"api_key": "x", "base_url": "https://api.openai.com"}))
	require.Error(t, validateCursorAccount(PlatformCursor, AccountTypeAPIKey, map[string]any{"api_key": "key\r\n"}))
	require.NoError(t, validateCursorAccount(PlatformOpenAI, AccountTypeOAuth, nil))
	_, err = cursorAccountClient(cursorTestAccount(), transport, func(url string) (string, error) {
		require.Equal(t, "https://api.cursor.com", url)
		return "", errors.New("blocked by deployment policy")
	})
	require.ErrorContains(t, err, "not allowed by URL policy")
}

func TestCursorCloudAccountTestIsReadOnly(t *testing.T) {
	calls := 0
	s := &AccountTestService{cfg: &config.Config{}, httpUpstream: cursorMockTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "https://api.cursor.com/v1/me", r.URL.String())
		require.True(t, HTTPUpstreamRedirectsDisabled(r.Context()))
		return cursorReply(200, `{"apiKeyName":"test-key","userEmail":"private@example.com"}`), nil
	})}
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/account/test", nil)
	require.NoError(t, s.testCursorConnection(c, cursorTestAccount()))
	require.Equal(t, 1, calls)
	require.Equal(t, "text/event-stream", rec.Header().Get("Content-Type"))
	require.Contains(t, rec.Body.String(), `"success":true`)
	require.NotContains(t, rec.Body.String(), "private@example.com")
}

func TestCursorCloudJSONKeepaliveErrorRemainsJSON(t *testing.T) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Header("Content-Type", "application/json")
	_, err := c.Writer.WriteString(" \n")
	require.NoError(t, err)
	s := &OpenAIGatewayService{}
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	_, err = s.Forward(c.Request.Context(), c, cursorTestAccount(), []byte(`{"model":"public","input":"hi","tools":[{}]}`))
	require.Error(t, err)
	require.True(t, json.Valid(w.Body.Bytes()))
	require.Equal(t, "invalid_request_error", gjson.Get(w.Body.String(), "error.type").String())
}

func TestCursorCloudExpiredRequestDoesNotCreateRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 0)
	defer cancel()
	calls := 0
	s := &OpenAIGatewayService{cursorKeyStore: newTestCursorStore(), httpUpstream: cursorMockTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, "/v1/agents", req.URL.Path)
		return nil, req.Context().Err()
	})}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequestWithContext(ctx, "POST", "/v1/responses", nil)
	result, err := s.Forward(ctx, c, cursorTestAccount(), []byte(`{"model":"public","input":"hi"}`))
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Nil(t, result)
	require.Zero(t, calls, "an expired request must not start a billable run")
	require.Equal(t, http.StatusGatewayTimeout, w.Code)
}

func TestCursorCloudCanceledCreateDoesNotWriteToDisconnectedClient(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &OpenAIGatewayService{cursorKeyStore: newTestCursorStore(), httpUpstream: cursorMockTransport(func(req *http.Request) (*http.Response, error) {
		cancel()
		return nil, req.Context().Err()
	})}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequestWithContext(ctx, "POST", "/v1/responses", nil)
	result, err := s.Forward(ctx, c, cursorTestAccount(), []byte(`{"model":"public","input":"hi"}`))
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, result)
	require.Empty(t, w.Body.String())
	require.True(t, IsResponseCommitted(c))
}

func TestCursorCloudCreateRateLimitIsAnOpenAIError(t *testing.T) {
	calls := 0
	s := &OpenAIGatewayService{cursorKeyStore: newTestCursorStore(), httpUpstream: cursorMockTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		return cursorReply(http.StatusTooManyRequests, "private upstream error body"), nil
	})}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	result, err := s.Forward(c.Request.Context(), c, cursorTestAccount(), []byte(`{"model":"public","input":"hi"}`))
	require.Error(t, err)
	require.Nil(t, result)
	require.Equal(t, 1, calls)
	require.Equal(t, http.StatusTooManyRequests, w.Code)
	require.Equal(t, "false", w.Header().Get("X-Should-Retry"))
	require.Equal(t, "rate_limit_error", gjson.GetBytes(w.Body.Bytes(), "error.type").String())
	require.NotContains(t, w.Body.String(), "private upstream error body")
}

func TestCursorCloudUsageLimitIsQuotaNotInvalidRequest(t *testing.T) {
	const upstream = `{"error":{"code":"usage_limit_exceeded","message":"On-demand usage is required. Enable on-demand usage at https://www.cursor.com/dashboard?tab=settings SECRET"}}`
	calls := 0
	s := &OpenAIGatewayService{cursorKeyStore: newTestCursorStore(), httpUpstream: cursorMockTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return cursorReply(http.StatusBadRequest, upstream), nil
	})}
	for _, tc := range []struct {
		name, path string
		body       []byte
		call       func(*OpenAIGatewayService, context.Context, *gin.Context, *Account, []byte) (*OpenAIForwardResult, error)
	}{
		{name: "chat", path: "/v1/chat/completions", body: []byte(`{"model":"public","stream":false,"messages":[{"role":"user","content":"hi"}],"max_tokens":16}`), call: func(s *OpenAIGatewayService, ctx context.Context, c *gin.Context, a *Account, b []byte) (*OpenAIForwardResult, error) {
			return s.ForwardAsChatCompletions(ctx, c, a, b, "", "")
		}},
		{name: "responses", path: "/v1/responses", body: []byte(`{"model":"public","input":[{"role":"user","content":"hi"}],"stream":false}`), call: func(s *OpenAIGatewayService, ctx context.Context, c *gin.Context, a *Account, b []byte) (*OpenAIForwardResult, error) {
			return s.Forward(ctx, c, a, b)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, nil)
			result, err := tc.call(s, c.Request.Context(), c, cursorTestAccount(), tc.body)
			require.Error(t, err)
			require.Nil(t, result)
			require.Equal(t, http.StatusTooManyRequests, w.Code)
			require.Equal(t, "insufficient_quota", gjson.GetBytes(w.Body.Bytes(), "error.type").String())
			require.Contains(t, w.Body.String(), "usage_limit_exceeded")
			require.NotContains(t, w.Body.String(), "SECRET")
			require.NotContains(t, w.Body.String(), "dashboard")
		})
	}
	require.Equal(t, 2, calls)
}

func TestCursorCloudUpstreamCreateTimeoutDoesNotFailOver(t *testing.T) {
	calls := 0
	s := &OpenAIGatewayService{cursorKeyStore: newTestCursorStore(), httpUpstream: cursorMockTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, "POST", req.Method)
		return cursorReply(http.StatusGatewayTimeout, ""), nil
	})}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	result, err := s.Forward(c.Request.Context(), c, cursorTestAccount(), []byte(`{"model":"public","input":"hi"}`))
	require.Error(t, err)
	var failover *UpstreamFailoverError
	require.False(t, errors.As(err, &failover))
	require.Nil(t, result)
	require.Equal(t, 1, calls)
	require.Equal(t, http.StatusGatewayTimeout, w.Code)
	require.Equal(t, "false", w.Header().Get("X-Should-Retry"))
}

func TestCursorCloudDefaultModelUsesAccountDefault(t *testing.T) {
	for _, tc := range []struct{ name, items, want string }{
		{"advertised ID", `[{"id":"another-model"},{"id":"default"}]`, "default"},
		{"advertised alias", `[{"id":"auto","aliases":["default"]}]`, "default"},
		{"no default selector", `[{"id":"another-model"}]`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := cursorTestAccount()
			delete(a.Credentials, "model_mapping")
			var calls []string
			s := &OpenAIGatewayService{cursorKeyStore: newTestCursorStore(), httpUpstream: cursorMockTransport(func(req *http.Request) (*http.Response, error) {
				calls = append(calls, req.Method+" "+req.URL.RequestURI())
				switch req.URL.Path {
				case "/v1/models":
					return cursorReply(200, `{"items":`+tc.items+`}`), nil
				case "/v1/agents":
					b, err := io.ReadAll(req.Body)
					require.NoError(t, err)
					require.Equal(t, "USER:\nhello", gjson.GetBytes(b, "prompt.text").String())
					require.Equal(t, tc.want != "", gjson.GetBytes(b, "model").Exists())
					require.Equal(t, tc.want, gjson.GetBytes(b, "model.id").String())
					return cursorReply(201, `{"agent":{"id":"a"},"run":{"id":"r","status":"FINISHED","result":"ok"}}`), nil
				default:
					return cursorReply(200, `{"runs":[{"id":"r","usage":{"inputTokens":1,"outputTokens":1,"cacheReadTokens":0,"cacheWriteTokens":0,"totalTokens":2}}]}`), nil
				}
			})}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			result, err := s.ForwardAsChatCompletions(c.Request.Context(), c, a, []byte(`{"model":"cursor-default","messages":[{"role":"user","content":"hello"}]}`), "", "")
			require.NoError(t, err)
			require.Equal(t, []string{"GET /v1/models", "POST /v1/agents", "GET /v1/agents/a/usage?runId=r"}, calls)
			require.Equal(t, "cursor-default", result.BillingModel)
			require.Equal(t, "cursor-default", gjson.GetBytes(w.Body.Bytes(), "model").String())
			if tc.want != "" {
				require.Equal(t, tc.want, result.UpstreamModel)
			}
		})
	}
}

func TestCursorCloudDefaultDiscoveryFailureDoesNotCreateRun(t *testing.T) {
	calls := 0
	s := &OpenAIGatewayService{cursorKeyStore: newTestCursorStore(), httpUpstream: cursorMockTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, "GET /v1/models", req.Method+" "+req.URL.Path)
		return cursorReply(http.StatusServiceUnavailable, ""), nil
	})}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	result, err := s.Forward(c.Request.Context(), c, cursorTestAccount(), []byte(`{"model":"cursor-default","input":"hi"}`))
	require.Error(t, err)
	require.Nil(t, result)
	require.Equal(t, 1, calls)
	require.Equal(t, http.StatusBadGateway, w.Code)
}

func TestCursorCloudResponsesRestoresCompositeAlias(t *testing.T) {
	ctx := WithCompositeRouteDecision(context.Background(), CompositeRouteDecision{
		Matched: true, TargetPlatform: PlatformCursor, PublicModel: "visible-to-client", UpstreamModel: "public",
	})
	s := &OpenAIGatewayService{cursorKeyStore: newTestCursorStore(), httpUpstream: cursorMockTransport(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/v1/agents":
			b, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, "composer", gjson.GetBytes(b, "model.id").String())
			return cursorReply(201, `{"agent":{"id":"a"},"run":{"id":"r","status":"FINISHED","result":"ok"}}`), nil
		case "/v1/agents/a/usage":
			return cursorReply(200, `{"runs":[{"id":"r","usage":{"inputTokens":1,"outputTokens":1,"cacheReadTokens":0,"cacheWriteTokens":0,"totalTokens":2}}]}`), nil
		default:
			t.Fatalf("unexpected path: %s", req.URL.Path)
			return nil, nil
		}
	})}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequestWithContext(ctx, "POST", "/v1/responses", nil)
	result, err := s.Forward(ctx, c, cursorTestAccount(), []byte(`{"model":"public","input":"Hi"}`))
	require.NoError(t, err)
	require.Equal(t, "composer", result.BillingModel)
	require.Equal(t, "visible-to-client", gjson.Get(w.Body.String(), "model").String())

	t.Run("failed JSON write keeps the metered run", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequestWithContext(ctx, "POST", "/v1/responses", nil)
		c.Writer = &failWriteResponseWriter{ResponseWriter: c.Writer}
		result, err := s.Forward(ctx, c, cursorTestAccount(), []byte(`{"model":"public","input":"Hi"}`))
		require.Error(t, err)
		require.NotNil(t, result)
		require.True(t, result.ClientDisconnect)
		require.Equal(t, 1, result.Usage.OutputTokens)
		require.True(t, IsResponseCommitted(c))
	})
}
