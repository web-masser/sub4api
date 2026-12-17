package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Only lookups should happen before the bridge runner claims the batch.
type cursorAdmissionCache struct {
	GatewayCache
	cursorincluded.RoundStore
	value string
}

func (s *cursorAdmissionCache) LoadCursorRound(context.Context, string) (string, error) {
	return s.value, nil
}

func TestCursorResponsesChangedToolsBeforeStream(t *testing.T) {
	const body = `{"model":"grok-4.6","stream":true,"input":[
		{"role":"user","content":"private question"},
		{"type":"function_call","call_id":"call_ci_test_lookup","name":"lookup","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_ci_test_lookup","output":"private result"}]}`
	in, err := cursorcloud.ParseInference([]byte(body), true, "")
	require.NoError(t, err)
	account := cursorTestAccount()
	account.Credentials[cursorAPIKeysField] = []any{map[string]any{"key": "other"}, map[string]any{"key": "pinned"}}
	calls, err := json.Marshal(in.Agent.ToolOutputCalls)
	require.NoError(t, err)
	prefix := "USER:\nprivate question"
	record, err := json.Marshal(map[string]any{
		"Issuer": "previous", "AccountID": account.ID, "CallerKeyID": 71,
		"Credential": sha256.Sum256([]byte("pinned")), "Profile": sha256.Sum256([]byte("original tool set")),
		"Model": sha256.Sum256([]byte("grok-4.6")), "LastUser": in.Agent.LastUserDigest,
		"PrefixLen": len(prefix), "Prefix": sha256.Sum256([]byte(prefix)), "Calls": sha256.Sum256(calls),
		"CallName": sha256.Sum256([]byte("lookup")),
		"Images":   sha256.Sum256([]byte("null")),
	})
	require.NoError(t, err)
	for _, tc := range []struct{ replace, with, change string }{
		{"grok-4.6", "grok-4.7", "model"},
		{"private question", "another question", "user"},
		{`"name":"lookup"`, `"name":"another"`, "calls"},
		{`{"type":"function_call_output"`, `{"type":"function_call","call_id":"call_ci_test_lookup","name":"lookup","arguments":{}},{"type":"function_call_output"`, ""},
		{"", "", ""},
	} {
		store := newTestCursorStore()
		service := &OpenAIGatewayService{cache: &cursorAdmissionCache{value: string(record)}, cursorKeyStore: store, httpUpstream: cursorMockTransport(nil)}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Set("api_key", &APIKey{ID: 71})
		var runs int
		res, err := service.forwardCursorWithRunner(t.Context(), c, account, []byte(strings.Replace(body, tc.replace, tc.with, 1)), "", true,
			func(_ context.Context, key string, _ cursorcloud.CreateAgentRequest, _ func() error, delta func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
				runs++
				require.Equal(t, "pinned", key)
				answer := "continued"
				require.NoError(t, delta(cursorincluded.Delta{Text: answer}))
				return cursorcloud.Run{ID: "new", Status: "FINISHED", Result: &answer}, &cursorcloud.Usage{InputTokens: 5, OutputTokens: 1, TotalTokens: 6}, nil
			})
		if tc.change != "" {
			require.Nil(t, res, "preflight must not produce a billing result")
			require.ErrorIs(t, err, cursorincluded.ErrInvalidToolOutput)
			require.Equal(t, http.StatusBadRequest, w.Code)
			require.NotContains(t, w.Body.String(), "response.created")
			require.Zero(t, runs)
			require.Empty(t, store.windows)
			detail := c.GetString(OpsUpstreamErrorDetailKey)
			require.Equal(t, tc.change, gjson.Get(detail, "context_change").String())
			if tc.change == "calls" {
				require.Equal(t, "name", gjson.Get(detail, "call_mismatch").String())
				require.EqualValues(t, 1, gjson.Get(detail, "assistant_call_count").Int())
				require.EqualValues(t, 1, gjson.Get(detail, "received_outputs").Int())
			}
			require.NotContains(t, detail, "private")
			continue
		}
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, w.Code)
		require.Equal(t, 1, runs)
		require.Contains(t, w.Body.String(), "event: response.completed")
		require.NotContains(t, w.Body.String(), "response.failed")
		require.Equal(t, "false", w.Header().Get("X-Should-Retry"))
	}
}

func TestCursorIncludedReportedUsageReachesBilling(t *testing.T) {
	for _, outcome := range []string{"tool_pause", "sdk_error", "completed", "recovered", "second_metered_error", "snapshot_recovered", "snapshot_metered"} {
		t.Run(outcome, func(t *testing.T) {
			logs := &openAIRecordUsageLogRepoStub{inserted: true}
			bills := &openAIRecordUsageBillingRepoStub{}
			svc := newOpenAIRecordUsageServiceWithBillingRepoForTest(logs, bills, &openAIRecordUsageUserRepoStub{}, &openAIRecordUsageSubRepoStub{}, nil)
			svc.cursorKeyStore = newTestCursorStore()
			svc.httpUpstream = cursorMockTransport(nil)
			account := cursorTestAccount()
			key := &APIKey{ID: 71}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			c.Set("api_key", key)
			body := []byte(`{"model":"grok-4.6","stream":true,"tools":[{"type":"function","name":"lookup"}],"input":"question"}`)
			sends := 0
			retry := outcome == "recovered" || outcome == "second_metered_error" || outcome == "snapshot_recovered"
			result, err := svc.forwardCursorWithRunner(t.Context(), c, account, body, "", true,
				func(_ context.Context, _ string, _ cursorcloud.CreateAgentRequest, _ func() error, _ func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
					sends++
					if outcome == "snapshot_recovered" && sends == 1 {
						return cursorcloud.Run{ID: "discarded", Status: "ERROR"}, nil,
							cursorcloud.IncludedStreamFailure(cursorcloud.IncludedStageTerminal, "sdk_snapshot", "ERROR", 4, cursorcloud.ProviderError(200, "overloaded", ""))
					}
					if retry && sends == 1 {
						return cursorcloud.Run{ID: "discarded", Status: "ERROR"}, nil,
							cursorcloud.IncludedStreamFailure(cursorcloud.IncludedStageTerminal, "sdk_status", "ERROR", 4, cursorcloud.ProviderError(200, "", ""))
					}
					text := "done"
					run := cursorcloud.Run{ID: "cursor-" + outcome, Status: "FINISHED", Result: &text}
					usage := &cursorcloud.Usage{InputTokens: 600, CacheReadTokens: 300, CacheWriteTokens: 100, OutputTokens: 32, TotalTokens: 1032}
					switch outcome {
					case "snapshot_metered":
						run.Status = "ERROR"
						return run, usage, cursorcloud.IncludedStreamFailure(cursorcloud.IncludedStageTerminal, "sdk_snapshot", "ERROR", 4, cursorcloud.ProviderError(200, "overloaded", ""))
					case "sdk_error", "second_metered_error":
						run.Status = "ERROR"
						return run, usage, cursorcloud.IncludedStreamFailure(cursorcloud.IncludedStageTerminal, "sdk_result", "ERROR", 7, cursorcloud.ProviderError(200, "internal", "interrupted"))
					case "tool_pause":
						text = ""
						run.ToolCalls = []cursorcloud.ToolCall{{ID: "call_ci_test_lookup", Name: "lookup", Arguments: "{}"}}
					}
					return run, usage, nil
				})
			if retry {
				require.Equal(t, 2, sends)
			} else {
				require.Equal(t, 1, sends)
			}
			require.NotNil(t, result)
			require.Equal(t, "cursor-"+outcome, result.RequestID)
			if outcome == "sdk_error" || outcome == "second_metered_error" || outcome == "snapshot_metered" {
				require.Error(t, err)
				require.Contains(t, w.Body.String(), "response.failed")
			} else {
				require.NoError(t, err)
				require.Contains(t, w.Body.String(), "response.completed")
			}
			if outcome == "tool_pause" {
				var added, done, final string
				for _, line := range strings.Split(w.Body.String(), "\n") {
					event := gjson.Parse(strings.TrimPrefix(line, "data: "))
					switch event.Get("type").String() {
					case "response.output_item.added":
						added = event.Get("item.id").String()
					case "response.output_item.done":
						done = event.Get("item.id").String()
					case "response.completed":
						final = event.Get("response.output.0.id").String()
						require.Equal(t, "call_ci_test_lookup", event.Get("response.output.0.call_id").String())
					}
				}
				require.NotEmpty(t, added)
				require.Equal(t, added, done)
				require.Equal(t, added, final)
			}
			require.NotNil(t, result)
			require.Equal(t, 1000, result.Usage.InputTokens)
			require.NoError(t, svc.RecordUsage(t.Context(), &OpenAIRecordUsageInput{
				Result: result, APIKey: key, User: &User{ID: 23}, Account: account,
			}))
			require.Equal(t, 1, bills.calls)
			require.Equal(t, 1, logs.calls)
			cmd := bills.lastCmd
			require.Equal(t, 600, cmd.InputTokens)
			require.Equal(t, 32, cmd.OutputTokens)
			require.Equal(t, 300, cmd.CacheReadTokens)
			require.Equal(t, 100, cmd.CacheCreationTokens)
			require.Positive(t, cmd.BalanceCost)
			require.InDelta(t, expectedOpenAICost(t, svc, "grok-4.6", result.Usage, 1.1).ActualCost, cmd.BalanceCost, 1e-12)
			require.InDelta(t, cmd.BalanceCost, logs.lastLog.ActualCost, 1e-12)
			require.Equal(t, cmd.RequestID, logs.lastLog.RequestID)
		})
	}
}

func TestCursorIncludedDiagnosticSurvivesForwardAndOpsQueue(t *testing.T) {
	for _, tc := range []struct {
		operation, body   string
		responses, stream bool
	}{
		{"inference", `{"model":"grok-4.6","stream":true,"input":"private-prompt"}`, true, true},
		{"inference", `{"model":"grok-4.6","messages":[{"role":"user","content":"private-prompt"}]}`, false, false},
		{"identity_check", `{"model":"grok-4.6","input":"private-prompt"}`, true, false},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			store := newTestCursorStore()
			account := cursorTestAccount()
			keys := []string{"private-first", "private-second"}
			account.Credentials[cursorAPIKeysField] = []any{map[string]any{"key": keys[0]}, map[string]any{"key": keys[1]}}
			if tc.operation == "identity_check" {
				account.Extra = map[string]any{AccountExtraCursorIdentityReplies: []string{"example"}}
			}
			s := &OpenAIGatewayService{cursorKeyStore: store, httpUpstream: cursorMockTransport(func(*http.Request) (*http.Response, error) {
				t.Fatal("unexpected Cloud request")
				return nil, nil
			})}
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			var used string
			_, err := s.forwardCursorWithRunner(t.Context(), c, account, []byte(tc.body), "", tc.responses,
				func(_ context.Context, key string, _ cursorcloud.CreateAgentRequest, _ func() error, delta func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
					require.Empty(t, used, "diagnostics must not retry")
					used = key
					if delta != nil {
						require.NoError(t, delta(cursorincluded.Delta{Thinking: "思考"}))
						require.NoError(t, delta(cursorincluded.Delta{Text: "part"}))
					}
					return cursorcloud.Run{ID: "private-id"}, nil, cursorcloud.IncludedStreamFailure(
						cursorcloud.IncludedStageTerminal, "sdk_result", "ERROR", 7,
						cursorcloud.ProviderError(200, "internal", "maximum context length exceeded: private-data"),
					)
				})
			require.Error(t, err)
			require.Contains(t, keys, used)
			require.Contains(t, w.Body.String(), "category=context_length")
			require.NotContains(t, w.Body.String()+err.Error(), "private")
			require.NotContains(t, w.Body.String(), "cursor_slot")
			require.NotContains(t, w.Body.String(), "上游 Key")
			if tc.stream {
				require.Contains(t, w.Body.String(), "event: response.failed")
				stream, ok := GetOpsStreamError(c)
				require.True(t, ok)
				require.Equal(t, 502, stream.IntendedStatus)
				require.Len(t, stream.UpstreamErrors, 1)
			} else {
				require.Equal(t, 502, w.Code)
			}
			require.Equal(t, cursorincluded.Endpoint, GetActualOpenAIUpstreamEndpoint(c))
			require.Contains(t, c.GetString(OpsUpstreamErrorMessageKey), "上下文过长")
			raw, ok := c.Get(OpsUpstreamErrorsKey)
			require.True(t, ok)
			entry := &OpsInsertErrorLogInput{UpstreamErrors: raw.([]*OpsUpstreamErrorEvent)}
			require.NoError(t, SanitizeOpsUpstreamErrorsForQueue(entry))
			require.NotNil(t, entry.UpstreamErrorsJSON)
			require.NotContains(t, *entry.UpstreamErrorsJSON, "private")
			events, err := ParseOpsUpstreamErrors(*entry.UpstreamErrorsJSON)
			require.NoError(t, err)
			require.Len(t, events, 1)
			event := events[0]
			require.Equal(t, "cursor_included", event.Kind)
			require.Equal(t, "context_length", event.Reason)
			require.Equal(t, tc.operation, event.Scope)
			require.Zero(t, event.UpstreamStatusCode)
			var detail cursorFailureDetail
			require.NoError(t, json.Unmarshal([]byte(event.Detail), &detail))
			require.Equal(t, used, keys[detail.Slot-1])
			require.Equal(t, 7, detail.Frames)
			require.Equal(t, 200, detail.HTTPStatus)
			require.True(t, detail.MessageHint)
			require.Equal(t, tc.stream, detail.HasDelta)
			require.Equal(t, tc.stream, detail.TextSent)
			if tc.stream {
				require.Equal(t, 4, detail.TextChars)
				require.Equal(t, 2, detail.ThinkingChars)
				require.Positive(t, detail.PromptChars)
				require.NotContains(t, event.Detail, "思考")
			}
			require.Contains(t, detail.Advice, "缩短")
			for _, window := range store.windows {
				require.False(t, window.Exhausted)
				require.Zero(t, window.BlockedTo)
				require.Empty(t, window.Leases)
			}
		})
	}
}
