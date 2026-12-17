package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorkeys"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Start with a complete transcript and a confirmed cache miss. Simulate
// Redis accepting it inside the runner, then receiving the same POST again.
type cursorReplayStore struct {
	GatewayCache
	cursorincluded.RoundStore
	claimed atomic.Bool
}

func (s *cursorReplayStore) LoadCursorRound(context.Context, string) (string, error) {
	if s.claimed.Load() {
		return "", cursorincluded.ErrRoundClaimed
	}
	return "", nil
}

const cursorReplayBody = `{"model":"grok-4.6","stream":true,"input":[
	{"role":"user","content":"question"},
	{"type":"function_call","call_id":"call_ci_test_retry","name":"lookup","arguments":"{}"},
	{"type":"function_call_output","call_id":"call_ci_test_retry","output":"original result"}]}`

type cursorReplayAttempt struct {
	w      *httptest.ResponseRecorder
	result *OpenAIForwardResult
	err    error
}

func cursorReplayPost(ctx context.Context, s *OpenAIGatewayService, account *Account, caller int64, body string, runner cursorIncludedRunner) cursorReplayAttempt {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", nil)
	c.Set("api_key", &APIKey{ID: caller})
	result, err := s.forwardCursorWithRunner(ctx, c, account, []byte(body), "", true, runner)
	return cursorReplayAttempt{w, result, err}
}

func TestCursorClaimedBatchReplay(t *testing.T) {
	for _, mode := range []string{"stream", "json"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				cache := &cursorReplayStore{}
				keys := newTestCursorStore()
				svc := &OpenAIGatewayService{cache: cache, cursorKeyStore: keys, httpUpstream: cursorMockTransport(nil)}
				account := cursorTestAccount()
				body := cursorReplayBody
				if mode == "json" {
					body = strings.Replace(body, "true", "false", 1)
				}
				ids := []string{"call_ci_test_retry"}
				var runs atomic.Int32
				complete := make(chan struct{})
				runner := func(_ context.Context, _ string, _ cursorcloud.CreateAgentRequest, _ func() error, delta func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
					runs.Add(1)
					cache.claimed.Store(true)
					<-complete
					answer := "only once"
					if delta != nil {
						if err := delta(cursorincluded.Delta{Text: answer}); err != nil {
							return cursorcloud.Run{}, nil, err
						}
					}
					return cursorcloud.Run{ID: "receipt", Status: "FINISHED", Result: &answer}, &cursorcloud.Usage{InputTokens: 5, OutputTokens: 1, TotalTokens: 6}, nil
				}
				send := func(ctx context.Context) <-chan cursorReplayAttempt {
					ch := make(chan cursorReplayAttempt, 1)
					go func() { ch <- cursorReplayPost(ctx, svc, account, 71, body, runner) }()
					return ch
				}
				first := send(ctx)
				synctest.Wait()
				require.True(t, cache.claimed.Load())
				id, found, err := svc.CursorContinuationAccountID(ctx, 71, ids)
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, account.ID, id)
				_, _, err = svc.CursorContinuationAccountID(ctx, 72, ids)
				require.ErrorIs(t, err, cursorincluded.ErrRoundClaimed)
				waitCtx, cancel := context.WithCancel(ctx)
				canceled := send(waitCtx)
				second := send(ctx)
				synctest.Wait()
				require.Empty(t, second)
				cancel()
				require.ErrorIs(t, (<-canceled).err, context.Canceled)
				close(complete)
				owner := <-first
				require.NoError(t, owner.err)
				require.NotNil(t, owner.result)
				require.Equal(t, 5, owner.result.Usage.InputTokens)
				require.Contains(t, owner.w.Body.String(), "only once")
				require.Empty(t, owner.w.Header().Get("X-Cursor-Replayed"))
				check := func(a cursorReplayAttempt) {
					require.NoError(t, a.err)
					require.Equal(t, http.StatusOK, a.w.Code)
					require.Equal(t, "true", a.w.Header().Get("X-Cursor-Replayed"))
					require.Equal(t, owner.w.Body.String(), a.w.Body.String())
					require.Nil(t, a.result, "a replay must not submit usage")
				}
				check(<-second)
				time.Sleep(13 * time.Second)
				check(<-send(ctx))
				time.Sleep(13 * time.Second)
				check(<-send(ctx))
				changedKey := cursorTestAccount()
				changedKey.Credentials["api_key"] = "rotated"
				otherAccount := cursorTestAccount()
				otherAccount.ID++
				for _, bad := range []cursorReplayAttempt{
					cursorReplayPost(ctx, svc, account, 71, strings.Replace(body, "original result", "different", 1), runner),
					cursorReplayPost(ctx, svc, account, 71, strings.Replace(body, "question", "changed", 1), runner),
					cursorReplayPost(ctx, svc, account, 72, body, runner),
					cursorReplayPost(ctx, svc, changedKey, 71, body, runner),
					cursorReplayPost(ctx, svc, otherAccount, 71, body, runner),
				} {
					require.ErrorIs(t, bad.err, cursorincluded.ErrRoundClaimed)
					require.NotContains(t, bad.w.Body.String(), "only once")
					require.Nil(t, bad.result)
				}
				time.Sleep(cursorReplyTTL)
				_, _, err = svc.CursorContinuationAccountID(ctx, 71, ids)
				require.ErrorIs(t, err, cursorincluded.ErrRoundClaimed)
				require.ErrorIs(t, (<-send(ctx)).err, cursorincluded.ErrRoundClaimed)
				require.EqualValues(t, 1, runs.Load())
				for _, window := range keys.windows {
					require.Len(t, window.Starts, 1)
				}
			})
		})
	}
}

func TestCursorClaimedBatchNoUnsafeReplay(t *testing.T) {
	for _, mode := range []string{"failed", "next_tool", "oversized"} {
		t.Run(mode, func(t *testing.T) {
			cache := &cursorReplayStore{}
			svc := &OpenAIGatewayService{cache: cache, cursorKeyStore: newTestCursorStore(), httpUpstream: cursorMockTransport(nil)}
			var runs int
			runner := func(_ context.Context, _ string, _ cursorcloud.CreateAgentRequest, _ func() error, _ func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
				runs++
				cache.claimed.Store(true)
				answer := "private"
				run := cursorcloud.Run{ID: "id", Status: "FINISHED", Result: &answer}
				switch mode {
				case "failed":
					return run, nil, errors.New("failed")
				case "next_tool":
					run.ToolCalls = []cursorcloud.ToolCall{{ID: "call_ci_private", Name: "lookup", Arguments: "{}"}}
				case "oversized":
					answer = strings.Repeat("private", cursorReplyLimit/6)
				}
				return run, &cursorcloud.Usage{InputTokens: 3, OutputTokens: 1, TotalTokens: 4}, nil
			}
			first := cursorReplayPost(t.Context(), svc, cursorTestAccount(), 71, cursorReplayBody, runner)
			require.Equal(t, mode == "failed", first.err != nil)
			retry := cursorReplayPost(t.Context(), svc, cursorTestAccount(), 71, cursorReplayBody, runner)
			require.ErrorIs(t, retry.err, cursorincluded.ErrRoundClaimed)
			require.NotContains(t, retry.w.Body.String(), "private")
			require.Nil(t, retry.result)
			require.Equal(t, 1, runs)
		})
	}
}

func TestCursorAdvancedReceiptWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := &cursorReplayStore{}
		keys := newTestCursorStore()
		svc := &OpenAIGatewayService{cache: cache, cursorKeyStore: keys, httpUpstream: cursorMockTransport(nil)}
		account := cursorTestAccount()
		var sends atomic.Int32
		release := make(chan struct{})
		runner := func(_ context.Context, _ string, _ cursorcloud.CreateAgentRequest, _ func() error, _ func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
			sends.Add(1)
			cache.claimed.Store(true)
			<-release
			return cursorcloud.Run{Status: "FINISHED", ToolCalls: []cursorcloud.ToolCall{
				{ID: "call_ci_secret", Name: "lookup", Arguments: "{}"},
			}}, nil, nil
		}
		post := func() <-chan cursorReplayAttempt {
			out := make(chan cursorReplayAttempt, 1)
			go func() { out <- cursorReplayPost(t.Context(), svc, account, 71, cursorReplayBody, runner) }()
			return out
		}
		first := post()
		synctest.Wait()
		require.True(t, cache.claimed.Load())
		waiters := make([]<-chan cursorReplayAttempt, 16)
		for i := range waiters {
			waiters[i] = post()
		}
		synctest.Wait()
		require.EqualValues(t, 1, sends.Load())
		close(release)
		owner := <-first
		require.NoError(t, owner.err)
		require.Contains(t, owner.w.Body.String(), "call_ci_secret")
		for _, w := range waiters {
			dup := <-w
			require.NoError(t, dup.err)
			require.Nil(t, dup.result)
			wire := dup.w.Body.String()
			require.NotContains(t, wire, "call_ci_secret")
			require.NotContains(t, wire, "response.completed")
			require.NotContains(t, wire, "function_call")
			require.NotContains(t, wire, "usage")
			require.Equal(t, 1, strings.Count(wire, "event: response.incomplete"))
			require.Equal(t, cursorincluded.BatchRef([]string{"call_ci_secret"}), dup.w.Header().Get("X-Cursor-Next-Batch-Ref"))
		}
		require.EqualValues(t, 1, sends.Load())
		for _, window := range keys.windows {
			require.Empty(t, window.Leases)
			require.Len(t, window.Starts, 1)
		}
	})
}

func TestCursorAdvancedReceiptBinding(t *testing.T) {
	key := cursorReplyKeyFor(71, []string{"call_ci_previous"})
	cfg := cursorkeys.Config{Key: "original"}
	req := cursorReplyRequest{account: 50, user: 55, group: 3, responses: true, stream: true, model: "grok-4.6", public: "public", body: cursorReplyDigest([]byte(cursorReplayBody))}
	lease := newCursorReplyLease(nil, key, req)
	const ref = "621a5a38b7de94de"
	marker := "advanced:" + lease.scope + ref
	signed := marker + ":" + lease.progressMAC(cfg.Key, ref)
	keys := []cursorkeys.Config{cfg}
	valid, err := lease.open(signed, keys)
	require.NoError(t, err)
	require.Equal(t, ref, valid.nextRef)
	require.Empty(t, valid.payload)
	for _, value := range []string{marker, strings.Replace(signed, ref, "1234567890abcdef", 1), signed[:len(signed)-1], marker + ":invalid"} {
		_, err = lease.open(value, keys)
		require.ErrorIs(t, err, cursorincluded.ErrRoundClaimed)
	}
	_, err = lease.open(signed, []cursorkeys.Config{{Key: "removed"}})
	require.ErrorIs(t, err, cursorincluded.ErrRoundClaimed)
	for _, edit := range []func(*cursorReplyRequest){
		func(r *cursorReplyRequest) { r.account++ },
		func(r *cursorReplyRequest) { r.user++ },
		func(r *cursorReplyRequest) { r.group++ },
		func(r *cursorReplyRequest) { r.model = "other" },
		func(r *cursorReplyRequest) { r.public = "other" },
		func(r *cursorReplyRequest) { r.stream = false },
		func(r *cursorReplyRequest) { r.responses = false },
		func(r *cursorReplyRequest) { r.body[0]++ },
	} {
		changed := req
		edit(&changed)
		_, err = newCursorReplyLease(nil, key, changed).open(signed, keys)
		require.ErrorIs(t, err, cursorincluded.ErrRoundClaimed)
	}
}
