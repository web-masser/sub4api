package cursorincluded_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorkeys"
	"github.com/MACOS-DO/sub4api/internal/repository"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type admission struct {
	service.AccountRepository
	cursorkeys.Store
}

func (*admission) UpdateCursorKey(_ context.Context, _ string, edit func(*cursorkeys.Window, time.Time) bool) error {
	edit(&cursorkeys.Window{}, time.Now())
	return nil
}

func gateway(t *testing.T, server *miniredis.Miniredis) *service.OpenAIGatewayService {
	rdb := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return service.NewOpenAIGatewayService(&admission{}, nil, nil, nil, nil, nil, repository.NewGatewayCache(rdb),
		&config.Config{}, nil, nil, nil, nil, nil, struct{ service.HTTPUpstream }{}, nil, nil, nil, nil, nil, nil, nil, nil)
}

func post(t *testing.T, gw *service.OpenAIGatewayService, input, tag string) (*httptest.ResponseRecorder, *service.OpenAIForwardResult, error) {
	return postAs(t, gw, input, tag, 71, 55, 51)
}

func postAs(t *testing.T, gw *service.OpenAIGatewayService, input, tag string, keyID, userID, accountID int64) (*httptest.ResponseRecorder, *service.OpenAIForwardResult, error) {
	t.Helper()
	body := []byte(fmt.Sprintf(`{"model":"grok-4.6","stream":true,"tools":[{"type":"function","name":"lookup"}],"metadata":{"request_id":%q},"input":[%s]}`, tag, input))
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", nil)
	apiKey := &service.APIKey{ID: keyID, UserID: userID, GroupID: &keyID}
	c.Set("api_key", apiKey)
	account := &service.Account{ID: accountID, Platform: service.PlatformCursor, Type: service.AccountTypeAPIKey, Credentials: map[string]any{"api_key": fmt.Sprintf("private-credential-%d", accountID)}}
	ids, err := cursorcloud.PendingToolOutputCallIDs(body, true)
	require.NoError(t, err)
	if len(ids) > 0 {
		id, found, err := gw.CursorContinuationForKey(ctx, apiKey, ids)
		if err != nil {
			return rec, nil, err
		}
		if found {
			require.Equal(t, account.ID, id)
			ctx = service.WithOpenAICursorIncludedContinuationAccount(ctx, id)
		} else {
			require.NotEqualValues(t, 71, keyID)
			require.Zero(t, id)
		}
	}
	result, err := gw.Forward(ctx, c, account, body)
	return rec, result, err
}

func appendOutput(t *testing.T, input string, rec *httptest.ResponseRecorder) string {
	t.Helper()
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		frame := gjson.Parse(strings.TrimPrefix(line, "data: "))
		if frame.Get("type").String() == "response.completed" {
			item := frame.Get("response.output.0")
			require.Equal(t, "function_call", item.Get("type").String())
			return input + "," + item.Raw + fmt.Sprintf(`,{"type":"function_call_output","call_id":%q,"output":"actual-result"}`, item.Get("call_id").String())
		}
	}
	t.Fatalf("missing completed response: %s", rec.Body.String())
	return ""
}

func TestCursorResponsesArgumentRoundTrip(t *testing.T) {
	for _, mode := range []string{"numeric", "repeated_delta", "input_object", "changed", "empty", "refreshed", "conflict"} {
		t.Run(mode, func(t *testing.T) {
			db := miniredis.RunT(t)
			gw := gateway(t, db)
			isolated := mode == "changed" || mode == "empty" || mode == "refreshed" || mode == "conflict"
			sends := cursorincluded.InstallArgumentBridgeForTest(t, isolated)
			const user = `{"role":"user","content":"private-question"}`
			w, _, err := post(t, gw, user, "first")
			require.NoError(t, err)
			original := appendOutput(t, user, w)
			const args = `"arguments":"{\"limit\":2,\"path\":\"original-private\"}"`
			require.Contains(t, original, args)
			input := original
			switch mode {
			case "numeric":
				input = strings.Replace(input, args, `"arguments":{"path":"original-private","limit":2.0}`, 1)
			case "repeated_delta":
				input = strings.Replace(input, args, `"arguments":"{\"limit\":2,\"path\":\"original-private\"}{\"limit\":2,\"path\":\"original-private\"}"`, 1)
			case "input_object":
				input = strings.Replace(input, args, `"input":{"limit":2,"path":"original-private"}`, 1)
			case "empty":
				input = strings.Replace(input, args, `"arguments":""`, 1)
			case "conflict":
				input = strings.Replace(input, args, `"arguments":"{\"limit\":2,\"path\":\"original-private\"}{\"path\":\"changed-private\"}"`, 1)
			case "changed", "refreshed":
				input = strings.Replace(input, "original-private", "changed-private", 1)
				if mode == "refreshed" {
					input = `{"role":"system","content":"updated clock"},` + input
				}
			}
			// A rejected attempt cannot consume or cancel the legitimate owner's batch.
			for _, bad := range []string{
				strings.Replace(input, "private-question", "another-user-message", 1),
				strings.Replace(input, `"name":"lookup"`, `"name":"another"`, 1),
			} {
				rejected, bill, err := post(t, gw, bad, "invalid")
				require.ErrorIs(t, err, cursorincluded.ErrInvalidToolOutput)
				require.Equal(t, http.StatusBadRequest, rejected.Code)
				require.Nil(t, bill)
				require.EqualValues(t, 1, sends.Load())
			}
			last, bill, err := post(t, gw, input, "second")
			require.NoError(t, err, last.Body.String())
			require.Equal(t, http.StatusOK, last.Code)
			require.NotNil(t, bill)
			require.Contains(t, last.Body.String(), "response.completed")
			require.NotContains(t, last.Body.String(), "function_call")
			if isolated {
				require.EqualValues(t, 2, sends.Load())
				require.Contains(t, last.Body.String(), "continued")
				require.Equal(t, 4, bill.Usage.InputTokens+bill.Usage.OutputTokens)
				require.Contains(t, last.Body.String(), `"total_tokens":4`)
			} else {
				require.EqualValues(t, 1, sends.Load())
				require.Contains(t, last.Body.String(), "live-answer")
			}
			before := sends.Load()
			for _, pause := range []time.Duration{10 * time.Second, 13 * time.Second} {
				db.FastForward(pause)
				retry, again, err := post(t, gateway(t, db), input, pause.String())
				require.NoError(t, err)
				require.Nil(t, again)
				require.Equal(t, "true", retry.Header().Get("X-Cursor-Replayed"))
				require.Equal(t, last.Body.String(), retry.Body.String())
			}
			_, _, err = post(t, gw, strings.Replace(input, "actual-result", "altered", 1), "altered")
			require.ErrorIs(t, err, cursorincluded.ErrRoundClaimed)
			require.Equal(t, before, sends.Load())
			for _, key := range db.Keys() {
				v, _ := db.Get(key)
				for _, secret := range []string{"private-question", "original-private", "changed-private", "actual-result"} {
					require.NotContains(t, v, secret)
				}
			}
		})
	}
}

func TestCursorRealGatewayReceipt(t *testing.T) {
	const success = `{"result":{"runId":"answer","status":"FINISHED","text":"private-answer","usage":{"inputTokens":5,"outputTokens":1,"totalTokens":6}}}`
	for _, mode := range []string{"same", "metadata", "replica", "sdk_status"} {
		t.Run(mode, func(t *testing.T) {
			db := miniredis.RunT(t)
			gw := gateway(t, db)
			frame := success
			if mode == "sdk_status" {
				frame = `{"sdkMessage":{"type":"status","message":{"status":"ERROR"}}}`
			}
			sends := cursorincluded.InstallReplayBridgeForTest(t, frame, 2)
			input := `{"role":"user","content":"private-question"}`
			for i := range 2 {
				w, _, err := post(t, gw, input, "original")
				require.NoError(t, err)
				if i == 1 {
					// A stale retry must not reissue the next operation.
					stale, usage, err := post(t, gw, input, "original")
					require.NoError(t, err)
					require.Nil(t, usage)
					require.NotContains(t, stale.Body.String(), "function_call")
					require.Contains(t, stale.Body.String(), "event: response.incomplete")
					require.NotContains(t, stale.Body.String(), "response.completed")
					require.NotContains(t, stale.Body.String(), "response.failed")
				}
				input = appendOutput(t, input, w)
			}
			last, result, err := post(t, gw, input, "original")
			if mode == "sdk_status" {
				require.ErrorContains(t, err, "sdk_status")
			} else {
				require.NoError(t, err)
				require.NotNil(t, result)
				require.Contains(t, last.Body.String(), "private-answer")
			}
			db.FastForward(13 * time.Second)
			tag := "original"
			switch mode {
			case "replica":
				gw = gateway(t, db)
			case "metadata":
				tag = "another-transport-id"
			}
			retry, usage, err := post(t, gw, input, tag)
			require.NoError(t, err)
			if mode == "sdk_status" {
				require.EqualValues(t, 2, sends.Load())
				require.NotNil(t, usage)
				require.Contains(t, retry.Body.String(), "continued")
				last = retry
			} else {
				require.EqualValues(t, 1, sends.Load())
				require.Nil(t, usage)
				require.Equal(t, last.Body.String(), retry.Body.String())
			}
			for _, key := range db.Keys() {
				value, _ := db.Get(key)
				for _, private := range []string{"private-answer", "private-credential", "private-question", "actual-result"} {
					require.NotContains(t, value, private)
				}
			}
			again, usage, err := post(t, gw, input, tag)
			require.NoError(t, err)
			require.Nil(t, usage)
			require.Equal(t, last.Body.String(), again.Body.String())
			_, _, err = post(t, gw, strings.ReplaceAll(input, "actual-result", "another-output"), tag)
			require.ErrorIs(t, err, cursorincluded.ErrRoundClaimed)
			if mode == "replica" {
				for _, key := range db.Keys() {
					value, _ := db.Get(key)
					if strings.HasPrefix(value, "sealed:") {
						require.NoError(t, db.Set(key, value[:len(value)-5]+"abc"))
						db.SetTTL(key, time.Minute)
					}
				}
				bad, bill, err := post(t, gateway(t, db), input, tag)
				require.ErrorIs(t, err, cursorincluded.ErrRoundClaimed)
				require.Nil(t, bill)
				require.NotContains(t, bad.Body.String(), "private-answer")
				db.FastForward(6 * time.Minute)
				_, _, err = post(t, gateway(t, db), input, tag)
				require.ErrorIs(t, err, cursorincluded.ErrRoundClaimed)
				require.EqualValues(t, 1, sends.Load())
			}
		})
	}
}

func TestCursorGatewayKeyChange(t *testing.T) {
	db := miniredis.RunT(t)
	issuer, replica := gateway(t, db), gateway(t, db)
	sends := cursorincluded.InstallToolBridgeFixture(t, "", 1, "{}", true, "actual-result")
	const user = `{"role":"user","content":"private-question"}`
	w, _, err := post(t, issuer, user, "issue")
	require.NoError(t, err)
	input := appendOutput(t, user, w)
	for _, uid := range []int64{0, 56} {
		_, bill, err := postAs(t, replica, input, "unauthorized", 72, uid, 52)
		require.ErrorIs(t, err, cursorincluded.ErrInvalidToolOutput)
		require.Nil(t, bill)
	}
	for _, bad := range []string{
		strings.Replace(input, "private-question", "changed", 1),
		`{"role":"system","content":"other"},` + input,
		strings.Replace(input, `"name":"lookup"`, `"name":"changed"`, 1),
		strings.Replace(input, `"arguments":"{}"`, `"arguments":"{\"x\":1}"`, 1),
	} {
		require.NotEqual(t, input, bad)
		rejected, bill, err := postAs(t, replica, bad, "tampered", 72, 55, 52)
		require.ErrorIs(t, err, cursorincluded.ErrInvalidToolOutput)
		require.Equal(t, http.StatusBadRequest, rejected.Code)
		require.Nil(t, bill)
	}
	require.EqualValues(t, 1, sends.Load())
	answer, bill, err := postAs(t, replica, input, "recover", 72, 55, 52)
	require.NoError(t, err, answer.Body.String())
	require.Contains(t, answer.Body.String(), "response.completed")
	require.Contains(t, answer.Body.String(), "continued")
	require.NotContains(t, answer.Body.String(), "function_call")
	require.NotNil(t, bill)
	require.Equal(t, 4, bill.Usage.InputTokens+bill.Usage.OutputTokens)
	retry, billedAgain, err := postAs(t, gateway(t, db), input, "retry", 72, 55, 52)
	require.NoError(t, err)
	require.Nil(t, billedAgain)
	require.Equal(t, answer.Body.String(), retry.Body.String())
	require.Equal(t, "true", retry.Header().Get("X-Cursor-Replayed"))
	for _, kid := range []int64{71, 73} {
		rejected, bill, err := postAs(t, issuer, input, "replay", kid, 55, 51)
		require.ErrorIs(t, err, cursorincluded.ErrRoundClaimed)
		require.Nil(t, bill)
		require.NotContains(t, rejected.Body.String(), "continued")
	}
	require.EqualValues(t, 2, sends.Load())
}

func TestCursorGatewayKeyChangeRace(t *testing.T) {
	db := miniredis.RunT(t)
	issuer := gateway(t, db)
	sends := cursorincluded.InstallToolBridgeFixture(t, "", 1, "{}", true, "actual-result")
	const user = `{"role":"user","content":"private-question"}`
	w, _, err := post(t, issuer, user, "issue")
	require.NoError(t, err)
	input := appendOutput(t, user, w)
	const n = 8
	start := make(chan struct{})
	billed := make(chan bool, n)
	for i := range n {
		replica := gateway(t, db)
		go func() {
			owner := false
			defer func() { billed <- owner }()
			<-start
			rec, bill, err := postAs(t, replica, input, fmt.Sprint(i), 72, 55, 52)
			owner = bill != nil
			if err != nil || !strings.Contains(rec.Body.String(), "response.completed") {
				t.Errorf("replica %d: missing final answer: %v", i, err)
			}
		}()
	}
	close(start)
	owners := 0
	for range n {
		if <-billed {
			owners++
		}
	}
	require.Equal(t, 1, owners)
	require.EqualValues(t, 2, sends.Load(), "initial tool request plus one tool-free answer")
}

func TestCursorGatewayInferenceWire(t *testing.T) {
	for _, mode := range []string{"four_frames", "short", "slow_close", "twice", "eof", "metered", "unknown_transient", "unknown_denied", "unknown_metered", "unknown_unresolved"} {
		t.Run(mode, func(t *testing.T) {
			gw := gateway(t, miniredis.RunT(t))
			sends := cursorincluded.InstallInferenceBridgeForTest(t, mode)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", nil)
			c.Set("api_key", &service.APIKey{ID: 71, UserID: 55})
			account := &service.Account{ID: 51, Platform: service.PlatformCursor, Type: service.AccountTypeAPIKey, Credentials: map[string]any{
				"cursor_api_keys": []any{map[string]any{"key": "private-one"}, map[string]any{"key": "private-two"}},
			}}
			body := []byte(`{"model":"grok-4.6","stream":true,"tools":[{"type":"function","name":"lookup"}],"input":"test" }`)
			res, err := gw.Forward(ctx, c, account, body)
			wire := rec.Body.String()
			require.NotContains(t, wire, "private-")
			require.NotContains(t, wire, "旧")
			require.Equal(t, 1, strings.Count(wire, "event: response.created"))
			var id string
			var seq int64
			for _, line := range strings.Split(wire, "\n") {
				if !strings.HasPrefix(line, "data: ") {
					continue
				}
				data := gjson.Parse(strings.TrimPrefix(line, "data: "))
				require.Equal(t, seq, data.Get("sequence_number").Int())
				seq++
				if next := data.Get("response.id").String(); next != "" {
					if id == "" {
						id = next
					}
					require.Equal(t, id, next)
				}
			}
			require.NotEmpty(t, id)
			if mode == "unknown_denied" {
				require.Contains(t, wire, "permission_denied")
			}
			if mode == "metered" || mode == "eof" || mode == "twice" || mode == "unknown_denied" || mode == "unknown_metered" || mode == "unknown_unresolved" {
				require.Error(t, err)
				require.Equal(t, 1, strings.Count(wire, "event: response.failed"))
				require.NotContains(t, wire, "response.completed")
				if mode == "twice" {
					require.EqualValues(t, 2, sends.Load())
				} else {
					require.EqualValues(t, 1, sends.Load())
				}
				if mode == "metered" || mode == "unknown_metered" {
					require.NotNil(t, res)
					require.Equal(t, 92, res.Usage.InputTokens)
					require.Equal(t, 4, res.Usage.OutputTokens)
				} else {
					require.Nil(t, res)
				}
				return
			}
			require.NoError(t, err)
			require.NotNil(t, res)
			require.EqualValues(t, 2, sends.Load())
			require.Equal(t, "recovered", res.RequestID)
			require.Equal(t, id, res.ResponseID)
			require.Equal(t, 99, res.Usage.InputTokens)
			require.Equal(t, 8, res.Usage.OutputTokens)
			require.NotContains(t, wire, "response.failed")
			require.Contains(t, wire, "final-answer")
			require.Contains(t, wire, `"total_tokens":107`)
			require.Equal(t, 1, strings.Count(wire, "event: response.completed"))
		})
	}
}
