package cursorincluded_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCursorChatRequiredToolResume(t *testing.T) {
	const named = `{"type":"function","function":{"name":"lookup"}}`
	for _, tc := range []struct {
		name, choice, resume           string
		prompt, result, text, thinking int
	}{
		{"13393170", `"required"`, `"required"`, 500368, 1261, 718, 176},
		{"f8587980", named, named, 392655, 12134, 1043, 636},
		{"auto", `"auto"`, `"auto"`, 30, 12, 42, 6},
		{"new_requirement", `"auto"`, `"required"`, 30, 12, 42, 6},
		{"sdk_error", `"required"`, `"required"`, 30, 12, 42, 6},
		{"missing_usage", named, named, 30, 12, 42, 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw := gateway(t, miniredis.RunT(t))
			out := strings.Repeat("r", tc.result)
			text := strings.Repeat("答", tc.text)
			thinking := strings.Repeat("思", tc.thinking)
			frames := fmt.Sprintf(`{"interactionUpdate":{"type":"thinking-delta","update":{"text":%q}}}
{"interactionUpdate":{"type":"text-delta","update":{"text":%q}}}
{"result":{"status":"FINISHED","runId":"chat-end","text":%q,"usage":{"inputTokens":301,"outputTokens":17}}}`, thinking, text, text)
			if tc.name == "sdk_error" {
				frames = strings.Replace(frames, `"status":"FINISHED"`, `"status":"ERROR","errorCode":"permission_denied"`, 1)
			}
			if tc.name == "missing_usage" {
				frames = strings.Replace(frames, `,"usage":{"inputTokens":301,"outputTokens":17}`, "", 1)
			}
			sends := cursorincluded.InstallToolBridgeFixture(t, frames, 1, "{}", false, out)
			messages := fmt.Sprintf(`{"role":"user","content":%q}`, strings.Repeat("q", tc.prompt))
			postChat := func(choice string) (*httptest.ResponseRecorder, *service.OpenAIForwardResult, error) {
				ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
				defer cancel()
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequestWithContext(ctx, "POST", "/v1/chat/completions", nil)
				c.Set("api_key", &service.APIKey{ID: 71, UserID: 55})
				account := &service.Account{ID: 50, Platform: service.PlatformCursor, Type: service.AccountTypeAPIKey, Credentials: map[string]any{"api_key": "private-credential"}}
				body := fmt.Sprintf(`{"model":"grok-4.6","stream":true,"stream_options":{"include_usage":true},"tools":[{"type":"function","function":{"name":"lookup"}}],"tool_choice":%s,"messages":[%s]}`, choice, messages)
				res, err := gw.ForwardAsChatCompletions(ctx, c, account, []byte(body), "", "")
				return w, res, err
			}
			first, _, err := postChat(tc.choice)
			require.NoError(t, err)
			messages += appendChatToolResult(t, first, out)
			last, result, err := postChat(tc.resume)
			require.EqualValues(t, 1, sends.Load())
			if tc.name == "sdk_error" || tc.name == "missing_usage" {
				require.Error(t, err)
				require.NotContains(t, last.Body.String(), `"finish_reason":"stop"`)
				require.NotContains(t, err.Error(), "tool_required")
				if tc.name == "sdk_error" {
					require.ErrorContains(t, err, "permission_denied")
					require.NotNil(t, result)
					require.Equal(t, 301, result.Usage.InputTokens)
				} else {
					require.Nil(t, result)
					require.ErrorContains(t, err, "usage_missing")
				}
				return
			}
			if tc.choice != tc.resume {
				require.ErrorContains(t, err, "tool_required")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, result)
			require.Equal(t, 301, result.Usage.InputTokens)
			wire := last.Body.String()
			require.NotContains(t, wire, "tool_required")
			require.NotContains(t, wire, "tool_calls")
			require.Equal(t, 1, strings.Count(wire, text))
			require.Equal(t, 1, strings.Count(wire, `"finish_reason":"stop"`))
			require.Equal(t, 1, strings.Count(wire, `"total_tokens":318`))
			require.Equal(t, 1, strings.Count(wire, "data: [DONE]"))
			again, charge, err := postChat(tc.resume)
			require.NoError(t, err)
			require.Nil(t, charge)
			require.Equal(t, wire, again.Body.String())
			require.EqualValues(t, 1, sends.Load())
		})
	}
}

func TestCursorChatRequiredToolMultipleRounds(t *testing.T) {
	gw := gateway(t, miniredis.RunT(t))
	sends := cursorincluded.InstallToolBridgeFixture(t,
		`{"result":{"status":"FINISHED","runId":"done","text":"all set","usage":{"inputTokens":400,"outputTokens":20}}}`,
		2, "{}", false, "actual-result")
	messages := `{"role":"user","content":"question"}`
	postChat := func() (*httptest.ResponseRecorder, *service.OpenAIForwardResult, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequestWithContext(ctx, "POST", "/v1/chat/completions", nil)
		c.Set("api_key", &service.APIKey{ID: 71, UserID: 55})
		account := &service.Account{ID: 50, Platform: service.PlatformCursor, Type: service.AccountTypeAPIKey, Credentials: map[string]any{"api_key": "private-credential"}}
		body := fmt.Sprintf(`{"model":"grok-4.6","stream":true,"tools":[{"type":"function","function":{"name":"lookup"}}],"tool_choice":"required","messages":[%s]}`, messages)
		result, err := gw.ForwardAsChatCompletions(ctx, c, account, []byte(body), "", "")
		return rec, result, err
	}
	first, _, err := postChat()
	require.NoError(t, err)
	messages += appendChatToolResult(t, first, "actual-result")
	second, _, err := postChat()
	require.NoError(t, err)
	messages += appendChatToolResult(t, second, "actual-result")
	final, result, err := postChat()
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, 400, result.Usage.InputTokens)
	require.EqualValues(t, 1, sends.Load())
	require.NotContains(t, final.Body.String(), "tool_required")
	require.Contains(t, final.Body.String(), "all set")
	require.Equal(t, 1, strings.Count(final.Body.String(), `"finish_reason":"stop"`))
}

func appendChatToolResult(t *testing.T, response *httptest.ResponseRecorder, output string) string {
	t.Helper()
	var id string
	for _, line := range strings.Split(response.Body.String(), "\n") {
		if candidate := gjson.Get(strings.TrimPrefix(line, "data: "), "choices.0.delta.tool_calls.0.id").String(); candidate != "" {
			id = candidate
		}
	}
	require.NotEmpty(t, id)
	return fmt.Sprintf(`,{"role":"assistant","tool_calls":[{"id":%q,"type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":%q,"content":%q}`, id, id, output)
}

func TestCursorAdvancedReceipt(t *testing.T) {
	db := miniredis.RunT(t)
	gw := gateway(t, db)
	sends := cursorincluded.InstallReplayBridgeForTest(t, `{"result":{"status":"FINISHED","text":"final-text","runId":"ended","usage":{"inputTokens":30,"outputTokens":5}}}`, 2)
	base := `{"role":"user","content":"private-question"}`
	first, _, err := post(t, gw, base, "req1")
	require.NoError(t, err)
	a := appendOutput(t, base, first)
	second, _, err := post(t, gw, a, "req2")
	require.NoError(t, err)
	b := appendOutput(t, a, second)
	stale, usage, staleErr := post(t, gateway(t, db), a, "new-trace")
	last, bill, err := post(t, gw, b, "req3")
	require.NoError(t, err)
	require.NotNil(t, bill)
	require.Contains(t, last.Body.String(), "final-text")
	require.NoError(t, staleErr)
	require.Nil(t, usage)
	require.Equal(t, 200, stale.Code)
	require.Equal(t, "false", stale.Header().Get("X-Should-Retry"))
	require.Equal(t, "next_tool_issued", stale.Header().Get("X-Cursor-Replay-State"))
	require.Len(t, stale.Header().Get("X-Cursor-Next-Batch-Ref"), 16)
	require.Equal(t, 1, strings.Count(stale.Body.String(), "event: response.incomplete"))
	require.Equal(t, 1, strings.Count(stale.Body.String(), "event: response.created"))
	require.NotContains(t, stale.Body.String(), "response.completed")
	require.NotContains(t, stale.Body.String(), "response.failed")
	require.NotContains(t, stale.Body.String(), "total_tokens")
	require.NotContains(t, stale.Body.String(), "function_call")
	require.NotContains(t, stale.Body.String(), "actual-result")
	final, usage, err := post(t, gateway(t, db), a, "delayed")
	require.NoError(t, err)
	require.Nil(t, usage)
	require.Contains(t, final.Body.String(), "event: response.incomplete")
	require.NotContains(t, final.Body.String(), "function_call")
	require.NotContains(t, final.Body.String(), "final-text")
	bad, _, err := post(t, gw, strings.Replace(a, "actual-result", "another", 1), "edited")
	require.ErrorIs(t, err, cursorincluded.ErrRoundClaimed)
	require.NotContains(t, bad.Body.String(), "final-text")
	for _, key := range db.Keys() {
		value, _ := db.Get(key)
		if strings.HasPrefix(value, "advanced:") {
			require.NotContains(t, value, "private-credential")
			require.NotContains(t, value, "call_ci_")
			require.NoError(t, db.Set(key, value+"a"))
			db.SetTTL(key, time.Minute)
		}
	}
	tampered, usage, err := post(t, gateway(t, db), a, "tampered")
	require.ErrorIs(t, err, cursorincluded.ErrRoundClaimed)
	require.Nil(t, usage)
	require.NotContains(t, tampered.Body.String(), "response.incomplete")
	db.FastForward(6 * time.Minute)
	_, _, err = post(t, gateway(t, db), a, "expired")
	require.ErrorIs(t, err, cursorincluded.ErrRoundClaimed)
	require.EqualValues(t, 1, sends.Load())
}
