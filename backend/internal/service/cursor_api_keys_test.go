package service

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorkeys"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// A transaction and a deterministic database clock for isolated gateway tests.
type testCursorStore struct {
	AccountRepository
	mu      sync.Mutex
	now     time.Time
	windows map[string]cursorkeys.Window
}

func newTestCursorStore() *testCursorStore {
	return &testCursorStore{now: time.Unix(1700000000, 0), windows: make(map[string]cursorkeys.Window)}
}

func cloneWindow(w cursorkeys.Window) cursorkeys.Window {
	w.Starts, w.Leases = slices.Clone(w.Starts), maps.Clone(w.Leases)
	w.AccountStarts = maps.Clone(w.AccountStarts)
	for id, starts := range w.AccountStarts {
		w.AccountStarts[id] = slices.Clone(starts)
	}
	return w
}

func (s *testCursorStore) UpdateCursorKey(ctx context.Context, id string, edit func(*cursorkeys.Window, time.Time) bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	w := cloneWindow(s.windows[id])
	if edit(&w, s.now) {
		s.windows[id] = w
	}
	return nil
}

func (s *testCursorStore) ReadCursorKeys(ctx context.Context, ids []string) (map[string]cursorkeys.Window, time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]cursorkeys.Window, len(ids))
	for _, id := range ids {
		out[id] = cloneWindow(s.windows[id])
	}
	return out, s.now, ctx.Err()
}

func TestCursorKeyConfiguration(t *testing.T) {
	legacy, err := CursorKeysForEdit(cursorTestAccount())
	require.NoError(t, err)
	require.Equal(t, []cursorkeys.Config{{Key: "only-upstream", RequestsPerMinute: 100, MaxConcurrency: 3}}, legacy)
	creds := map[string]any{
		"api_key": "old",
		cursorAPIKeysField: []any{
			map[string]any{"key": " first "},
			map[string]any{"key": "second", "requests_per_minute": 17, "max_concurrency": 2},
		},
	}
	require.NoError(t, prepareCursorCredentials(PlatformCursor, AccountTypeAPIKey, creds))
	require.Equal(t, "first", creds["api_key"])
	merged := MergePreservingSensitiveCreds(creds, map[string]any{"base_url": "https://api.cursor.com"})
	cfg, err := cursorKeyConfigs(merged)
	require.NoError(t, err)
	require.Equal(t, []cursorkeys.Config{
		{Key: "first", RequestsPerMinute: 100, MaxConcurrency: 3},
		{Key: "second", RequestsPerMinute: 17, MaxConcurrency: 2},
	}, cfg)
	for _, invalid := range []any{
		nil, []any{}, "not-an-array", make([]any, 65),
		[]any{map[string]any{"key": " "}}, []any{map[string]any{"key": "secret:value"}},
		[]any{map[string]any{"key": "same"}, map[string]any{"key": " same "}},
		[]any{map[string]any{"key": "secret", "max_concurrency": 0}},
		[]any{map[string]any{"key": "secret", "requests_per_minute": 1.5}},
	} {
		_, err := cursorKeyConfigs(map[string]any{"api_key": "fallback", cursorAPIKeysField: invalid})
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret")
	}
	ordinary := &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": "ordinary"}}
	_, err = CursorKeysForEdit(ordinary)
	require.Error(t, err)
	require.NoError(t, prepareCursorCredentials(ordinary.Platform, ordinary.Type, ordinary.Credentials))
	require.NotContains(t, ordinary.Credentials, cursorAPIKeysField)
	require.NotContains(t, RedactAuditBody([]byte(`{"credentials":{"cursor_api_keys":[{"key":"private-value"}]}}`), "application/json"), "private-value")
}

func TestCursorKeyAdmissionRacesAndCooldown(t *testing.T) {
	ctx := context.Background()
	store := newTestCursorStore()
	keys := []cursorkeys.Config{
		{Key: "first", RequestsPerMinute: 9, MaxConcurrency: 2},
		{Key: "second", RequestsPerMinute: 9, MaxConcurrency: 3},
	}
	leases := make(chan *cursorkeys.Lease, 64)
	var wg sync.WaitGroup
	for range 64 {
		wg.Go(func() {
			l, _, err := cursorkeys.Acquire(ctx, store, 1, keys, time.Minute)
			if err == nil {
				leases <- l
			} else if !errors.Is(err, cursorkeys.ErrBusy) {
				t.Errorf("unexpected admission error: %v", err)
			}
		})
	}
	wg.Wait()
	close(leases)
	for i, key := range keys {
		status := key.StatusAt(store.windows[key.ID()], store.now)
		require.Equal(t, "busy", status.State)
		require.Equal(t, i+2, status.ActiveConcurrency)
		require.Equal(t, i+2, status.RequestsLastMin)
	}
	for l := range leases {
		require.NoError(t, l.Finish(ctx, false, 0))
	}
	// Lowering the limit uses the existing starts, not a new window.
	keys = keys[:1]
	keys[0].RequestsPerMinute = 2
	store.now = store.now.Add(59999 * time.Millisecond)
	_, delay, err := cursorkeys.Acquire(ctx, store, 1, keys, time.Minute)
	require.ErrorIs(t, err, cursorkeys.ErrBusy)
	require.Equal(t, time.Millisecond, delay)
	store.now = store.now.Add(time.Millisecond)
	l, _, err := cursorkeys.Acquire(ctx, store, 1, keys, time.Minute)
	require.NoError(t, err)
	require.NoError(t, l.Block(ctx, false, 7*time.Second))
	require.Equal(t, 1, keys[0].StatusAt(store.windows[keys[0].ID()], store.now).ActiveConcurrency)
	require.NoError(t, l.Finish(ctx, false, 0))
	_, delay, err = cursorkeys.Acquire(ctx, store, 1, keys, time.Minute)
	require.ErrorIs(t, err, cursorkeys.ErrBusy)
	require.Equal(t, 7*time.Second, delay)
	store.now = store.now.Add(7 * time.Second)
	_, _, err = cursorkeys.Acquire(ctx, store, 1, keys, time.Minute)
	require.NoError(t, err)
	// A process crash must not leave the key permanently busy.
	store.now = store.now.Add(time.Minute)
	require.Equal(t, "ready", keys[0].StatusAt(store.windows[keys[0].ID()], store.now).State)
}

func TestCursorKeySchedulerFailsClosed(t *testing.T) {
	s := &OpenAIGatewayService{
		httpUpstream: cursorMockTransport(func(*http.Request) (*http.Response, error) {
			t.Fatal("must not contact Cursor when the shared store is unavailable")
			return nil, nil
		}),
	}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	result, err := s.Forward(c.Request.Context(), c, cursorTestAccount(), []byte(`{"model":"public","input":"hi"}`))
	require.Error(t, err)
	require.Nil(t, result)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
}

func TestCursorOneForwardCountsOnlyTheSelectedAccountAndKey(t *testing.T) {
	store := newTestCursorStore()
	a, b := cursorTestAccount(), cursorTestAccount()
	b.ID++
	// Same credentials in two model accounts; even the two different secrets
	// have the same displayed suffix. Neither a suffix nor a row index is an ID.
	keys := []string{"fake-opus-test-abcd", "fake-grok-test-abcd"}
	a.Credentials[cursorAPIKeysField] = []any{map[string]any{"key": keys[0]}, map[string]any{"key": keys[1]}}
	b.Credentials[cursorAPIKeysField] = []any{map[string]any{"key": keys[1]}, map[string]any{"key": keys[0]}}
	admin := &adminServiceImpl{accountRepo: store}
	var used string
	check := func(active int) {
		t.Helper()
		rows, err := admin.CursorKeyStatuses(t.Context(), []*Account{b, a})
		require.NoError(t, err)
		require.Len(t, rows[a.ID], 2)
		require.Len(t, rows[b.ID], 2)
		for i, key := range keys {
			want, inFlight := 0, 0
			if key == used {
				want, inFlight = 1, active
			}
			require.Equal(t, want, rows[a.ID][i].RequestsLastMin)
			require.Equal(t, inFlight, rows[a.ID][i].ActiveConcurrency)
			require.Zero(t, rows[b.ID][i].RequestsLastMin)
			require.Zero(t, rows[b.ID][i].ActiveConcurrency)
			require.Equal(t, "ready", rows[a.ID][i].State)
			require.Equal(t, "ready", rows[b.ID][i].State)
		}
	}
	calls := 0
	s := &OpenAIGatewayService{cursorKeyStore: store, httpUpstream: cursorMockTransport(func(req *http.Request) (*http.Response, error) {
		calls++
		used, _, _ = req.BasicAuth()
		require.Contains(t, keys, used)
		check(1)
		return cursorReply(502, `{"error":{"code":"upstream_error","message":"temporary upstream failure"}}`), nil
	})}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	_, err := s.Forward(t.Context(), c, a, []byte(`{"model":"claude-opus-5.5","input":"hi"}`))
	require.Error(t, err)
	require.Equal(t, 1, calls)
	check(0)
	check(0) // polling the admin page is read-only
	store.now = store.now.Add(time.Minute)
	used = ""
	check(0)
}

func TestCursorKeyFeedbackSurvivesEditsAndNewGateway(t *testing.T) {
	store := newTestCursorStore()
	account := cursorTestAccount()
	account.Credentials[cursorAPIKeysField] = []any{
		map[string]any{"key": "secret-first-1234"},
		map[string]any{"key": "secret-second-5678"},
	}
	var calls []string
	upstream := cursorMockTransport(func(req *http.Request) (*http.Response, error) {
		key, _, _ := req.BasicAuth()
		calls = append(calls, key)
		if len(calls) == 1 {
			return cursorReply(429, `{"error":{"code":"insufficient_quota"}}`), nil
		}
		resp := cursorReply(429, `{"error":{"code":"rate_limit_exceeded"}}`)
		resp.Header.Set("Retry-After", "7")
		return resp, nil
	})
	forward := func() *httptest.ResponseRecorder {
		gateway := &OpenAIGatewayService{httpUpstream: upstream, cursorKeyStore: store}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
		_, err := gateway.Forward(c.Request.Context(), c, account, []byte(`{"model":"public","input":"hi"}`))
		require.Error(t, err)
		require.Equal(t, http.StatusTooManyRequests, w.Code)
		require.NotContains(t, w.Body.String(), "secret")
		return w
	}
	require.Contains(t, forward().Body.String(), "insufficient_quota")
	require.Len(t, calls, 1, "never replay a create on another key")
	account.ID++
	keys, err := CursorKeysForEdit(account)
	require.NoError(t, err)
	slices.Reverse(keys)
	keys[0].MaxConcurrency++
	account.Credentials[cursorAPIKeysField] = keys
	require.Contains(t, forward().Body.String(), "rate_limit_error")
	require.Len(t, calls, 2)
	require.NotEqual(t, calls[0], calls[1])
	require.Equal(t, "7", forward().Header().Get("Retry-After"))
	require.Len(t, calls, 2)
	admin := &adminServiceImpl{accountRepo: store}
	snapshot, err := admin.CursorKeyStatuses(context.Background(), []*Account{account, {Platform: PlatformOpenAI}})
	require.NoError(t, err)
	require.Len(t, snapshot, 1)
	require.Len(t, snapshot[account.ID], 2)
	b, err := json.Marshal(snapshot)
	require.NoError(t, err)
	require.NotContains(t, string(b), "secret")
	for i, row := range snapshot[account.ID] {
		require.Zero(t, row.ActiveConcurrency)
		if keys[i].Key == calls[0] {
			require.Zero(t, row.RequestsLastMin) // the first request was sent by the original account
			require.NotNil(t, row.KeyTotals)
			require.Equal(t, 1, row.KeyTotals.RequestsLastMin)
			require.Equal(t, "disabled", row.State)
			require.NotNil(t, row.RemainingQuota)
			require.Zero(t, *row.RemainingQuota)
		} else {
			require.Equal(t, 1, row.RequestsLastMin)
			require.Equal(t, "cooling", row.State)
			require.Nil(t, row.RemainingQuota)
		}
	}
	store.now = store.now.Add(7 * time.Second)
	forward()
	require.Len(t, calls, 3)
	require.Equal(t, calls[1], calls[2])
	account.Credentials = map[string]any{"api_key": calls[0]}
	store.now = store.now.Add(48 * time.Hour)
	require.Contains(t, forward().Body.String(), "insufficient_quota")
	require.Len(t, calls, 3)
}

func TestCursorIncludedResponsesOutOfUsageDisablesOnlyLeasedKey(t *testing.T) {
	const notice = "Increase limits for faster responses You're out of usage. Switch to Auto or Composer 2.5, or ask your admin to increase your limit to continue."
	for _, classify := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			store := newTestCursorStore()
			account := cursorTestAccount()
			other := cursorTestAccount()
			other.ID++
			keys := []string{"private-first-1111", "private-second-2222"}
			account.Credentials[cursorAPIKeysField] = []any{map[string]any{"key": keys[0]}, map[string]any{"key": keys[1]}}
			other.Credentials = account.Credentials
			if classify {
				account.Extra = map[string]any{AccountExtraCursorIdentityReplies: []string{"test"}}
			}
			var used []string
			forward := func() *httptest.ResponseRecorder {
				s := &OpenAIGatewayService{cursorKeyStore: store, httpUpstream: cursorMockTransport(func(*http.Request) (*http.Response, error) {
					t.Fatal("Included should not create a Cloud Agent")
					return nil, nil
				})}
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
				_, err := s.forwardCursorWithRunner(t.Context(), c, account, []byte(`{"model":"grok-4.5","input":"hi","stream":true}`), "", true,
					func(_ context.Context, key string, req cursorcloud.CreateAgentRequest, _ func() error, _ func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
						used = append(used, key)
						require.Equal(t, "grok-4.5", req.Model.ID)
						return cursorcloud.Run{}, nil, cursorcloud.ProviderError(502, "upstream_error", notice)
					})
				require.Error(t, err)
				require.Contains(t, w.Body.String(), `"code":"insufficient_quota"`)
				require.NotContains(t, w.Body.String(), "private-")
				return w
			}
			first := forward()
			if classify {
				require.Len(t, used, 2)
				require.NotEqual(t, used[0], used[1], "only the identity check may retry on a different key")
				require.Equal(t, 429, first.Code) // before the SSE response starts
			} else {
				require.Len(t, used, 1)
				require.Contains(t, first.Body.String(), "event: response.failed")
				require.NotContains(t, first.Body.String(), "event: response.completed")
			}
			rows, err := (&adminServiceImpl{accountRepo: store}).CursorKeyStatuses(t.Context(), []*Account{account, other})
			require.NoError(t, err)
			for i, key := range keys {
				row, copyRow := rows[account.ID][i], rows[other.ID][i]
				require.Zero(t, copyRow.RequestsLastMin)
				require.Zero(t, row.ActiveConcurrency)
				if slices.Contains(used, key) {
					require.Equal(t, 1, row.RequestsLastMin)
					require.Equal(t, "disabled", row.State)
					require.Equal(t, "disabled", copyRow.State)
					require.NotNil(t, row.RemainingQuota)
					require.Zero(t, *row.RemainingQuota)
				} else {
					require.Zero(t, row.RequestsLastMin)
					require.Equal(t, "ready", row.State)
					require.Nil(t, row.RemainingQuota)
				}
			}
			store.now = store.now.Add(24 * time.Hour)
			forward()
			require.Len(t, used, 2)
			require.NotEqual(t, used[0], used[1], "next request must skip the exhausted credential")
			forward()
			require.Len(t, used, 2, "all exhausted: no more upstream calls")
		})
	}
}
