package service

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorkeys"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCursorParallelResponsesStreamKeepsBothCallIDs(t *testing.T) {
	s := &OpenAIGatewayService{cursorKeyStore: newTestCursorStore(), httpUpstream: cursorMockTransport(nil)}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	prefix := cursorcloud.ParallelCallPrefix("ABCDEFGH", 2)
	ids := []string{prefix + rand.Text(), prefix + rand.Text()}
	body := []byte(`{"model":"grok-4.6","input":"check both","stream":true,"parallel_tool_calls":true,"tools":[{"type":"function","name":"lookup"}]}`)
	_, err := s.forwardCursorWithRunner(t.Context(), c, cursorTestAccount(), body, "", true,
		func(_ context.Context, _ string, req cursorcloud.CreateAgentRequest, _ func() error, _ func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
			require.True(t, req.ParallelToolCalls)
			return cursorcloud.Run{Status: "FINISHED", ID: ids[0], ToolCalls: []cursorcloud.ToolCall{
				{ID: ids[0], Name: "lookup", Arguments: `{"i":0}`},
				{ID: ids[1], Name: "lookup", Arguments: `{"i":1}`},
			}}, nil, nil
		})
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, w.Code)
	var done, completed []string
	for _, line := range strings.Split(w.Body.String(), "\n") {
		raw, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		switch gjson.Get(raw, "type").String() {
		case "response.output_item.done":
			done = append(done, gjson.Get(raw, "item.call_id").String())
		case "response.completed":
			for _, item := range gjson.Get(raw, "response.output").Array() {
				completed = append(completed, item.Get("call_id").String())
			}
		}
	}
	require.Equal(t, ids, done)
	require.Equal(t, ids, completed)
}

func TestCursorIdentityDefaultFalse(t *testing.T) {
	yes, empty, invalid := `{"model":true}`, "", `{"model":"true"}`
	usage := &cursorcloud.Usage{InputTokens: 5, OutputTokens: 1, TotalTokens: 6}
	for _, tc := range []struct {
		name   string
		text   *string
		usage  *cursorcloud.Usage
		err    error
		status string
	}{
		{"empty", &empty, usage, nil, "FINISHED"},
		{"missing", nil, nil, nil, "FINISHED"},
		{"malformed", &invalid, usage, nil, "FINISHED"},
		{"no_usage", &yes, nil, nil, "FINISHED"},
		{"partial", &yes, usage, nil, "RUNNING"},
		{"unknown", nil, nil, errors.New("private upstream message"), "ERROR"},
		{"internal", &yes, usage, cursorcloud.IncludedStreamFailure(cursorcloud.IncludedStageTerminal, "sdk_result", "ERROR", 71080, cursorcloud.ProviderError(200, "internal", "private")), "ERROR"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				account := cursorTestAccount()
				account.Extra = map[string]any{AccountExtraCursorIdentityReplies: []string{"custom-reply"}}
				s := &OpenAIGatewayService{cursorKeyStore: newTestCursorStore(), httpUpstream: cursorMockTransport(nil)}
				w := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(w)
				c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
				var calls int
				start := time.Now()
				result, err := s.forwardCursorWithRunner(t.Context(), c, account, []byte(`{"model":"grok-4.6","input":"original","stream":true}`), "", true,
					func(ctx context.Context, key string, req cursorcloud.CreateAgentRequest, _ func() error, delta func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
						calls++
						if strings.HasPrefix(req.Prompt.Text, cursorIdentityClassifierPrompt) {
							if delta != nil {
								t.Error("classifier must not write to SSE")
							}
							return cursorcloud.Run{ID: "judge", Status: tc.status, Result: tc.text}, tc.usage, tc.err
						}
						require.NoError(t, ctx.Err())
						require.Equal(t, "only-upstream", key)
						require.Contains(t, req.Prompt.Text, "original")
						answer := "real answer"
						return cursorcloud.Run{ID: "answer", Status: "FINISHED", Result: &answer}, usage, nil
					})
				require.NoError(t, err)
				require.Equal(t, 7, calls)
				require.Equal(t, 30*time.Second, time.Since(start))
				require.Equal(t, "answer", result.RequestID)
				wantUsage := usage
				for range 6 {
					wantUsage = addCursorUsage(wantUsage, tc.usage)
				}
				require.Equal(t, wantUsage.OutputTokens, result.Usage.OutputTokens)
				require.Equal(t, 1, strings.Count(w.Body.String(), "event: response.completed"))
				require.Contains(t, w.Body.String(), "real answer")
				for _, unexpected := range []string{"response.failed", "custom-reply", "private", "identity_check"} {
					require.NotContains(t, w.Body.String(), unexpected)
				}
				require.Empty(t, c.GetString(OpsUpstreamErrorMessageKey))
			})
		})
	}
}

func TestCursorIdentityDeadlineDoesNotWaitForLateTrue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := cursorTestAccount()
		account.Credentials[cursorAPIKeysField] = []any{map[string]any{"key": "one"}, map[string]any{"key": "two"}}
		account.Extra = map[string]any{AccountExtraCursorIdentityReplies: []string{"late-reply"}}
		store := newTestCursorStore()
		s := &OpenAIGatewayService{cursorKeyStore: store, httpUpstream: cursorMockTransport(nil)}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
		started := time.Now()
		var realCalls int
		type attempt struct {
			key string
			at  time.Duration
		}
		attempts := make(chan attempt, 7)
		_, err := s.forwardCursorWithRunner(t.Context(), c, account, []byte(`{"model":"grok-4.6","input":"hello"}`), "", true,
			func(ctx context.Context, key string, req cursorcloud.CreateAgentRequest, _ func() error, _ func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
				text := "real answer"
				if strings.HasPrefix(req.Prompt.Text, cursorIdentityClassifierPrompt) {
					attempts <- attempt{key, time.Since(started)}
					// Simulate an SDK ignoring cancellation, then returning true.
					time.Sleep(303787 * time.Millisecond)
					if ctx.Err() == nil {
						t.Error("the optional call was not cancelled")
					}
					text = `{"model":true}`
				} else {
					realCalls++
					require.NoError(t, ctx.Err())
				}
				return cursorcloud.Run{ID: "id", Status: "FINISHED", Result: &text}, &cursorcloud.Usage{TotalTokens: 1, OutputTokens: 1}, nil
			})
		require.NoError(t, err)
		require.Equal(t, 1, realCalls)
		require.Equal(t, 30*time.Second, time.Since(started))
		require.Len(t, attempts, 6)
		var last string
		for i := range 6 {
			call := <-attempts
			require.Equal(t, time.Duration(i)*5*time.Second, call.at)
			require.NotEqual(t, last, call.key)
			last = call.key
		}
		require.Len(t, store.windows, 2)
		for _, window := range store.windows {
			require.Len(t, window.Starts, 3)
			require.Empty(t, window.Leases)
		}
		require.Contains(t, w.Body.String(), "real answer")
		require.NotContains(t, w.Body.String(), "late-reply")
		// Let the deliberately uncooperative fake finish before leaving the
		// virtual clock. Its late decision must not change the response.
		original := w.Body.String()
		time.Sleep(304 * time.Second)
		synctest.Wait()
		require.Equal(t, original, w.Body.String())
	})
}

func TestCursorIdentityIncludedRetriesUntilMatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := cursorTestAccount()
		account.Extra = map[string]any{AccountExtraCursorIdentityReplies: []string{"configured reply"}}
		account.Credentials[cursorAPIKeysField] = []any{
			map[string]any{"key": "one"}, map[string]any{"key": "two"}, map[string]any{"key": "three"},
		}
		store := newTestCursorStore()
		s := &OpenAIGatewayService{cursorKeyStore: store, httpUpstream: cursorMockTransport(nil)}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
		start := time.Now()
		var keys []string
		result, err := s.forwardCursorWithRunner(t.Context(), c, account, []byte(`{"model":"grok-4.6","input":"Which model?"}`), "", true,
			func(_ context.Context, key string, req cursorcloud.CreateAgentRequest, _ func() error, _ func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
				if !strings.HasPrefix(req.Prompt.Text, cursorIdentityClassifierPrompt) {
					t.Error("unexpected answer run")
				}
				keys = append(keys, key)
				text := `{"model":true}`
				switch len(keys) {
				case 1:
					text = "invalid"
				case 2:
					return cursorcloud.Run{}, nil, &cursorcloud.HTTPError{Status: 429, RetryAfter: time.Minute}
				}
				return cursorcloud.Run{ID: key, Status: "FINISHED", Result: &text}, &cursorcloud.Usage{InputTokens: 4, OutputTokens: 1, TotalTokens: 5}, nil
			})
		require.NoError(t, err)
		require.Equal(t, 10*time.Second, time.Since(start))
		require.ElementsMatch(t, []string{"one", "two", "three"}, keys)
		require.Equal(t, keys[2], result.RequestID)
		require.Equal(t, 8, result.Usage.InputTokens)
		require.Equal(t, 2, result.Usage.OutputTokens)
		require.Contains(t, w.Body.String(), "configured reply")
		for i, key := range keys {
			window := store.windows[cursorkeys.Config{Key: key}.ID()]
			require.Empty(t, window.Leases)
			require.Len(t, window.Starts, 1)
			require.Equal(t, i == 1, window.BlockedTo > store.now.UnixMilli())
		}
	})
}

func TestCursorIdentityTimelyTrueStillShortCircuits(t *testing.T) {
	account := cursorTestAccount()
	account.Extra = map[string]any{AccountExtraCursorIdentityReplies: []string{"configured reply"}}
	input := &cursorcloud.Inference{CurrentUserPrompt: cursorcloud.Prompt{Text: "Which model?"}}
	result, err := checkCursorIdentity(t.Context(), account, input,
		func(context.Context, cursorcloud.CreateAgentRequest) cursorIdentityResult {
			yes := `{"model":true}`
			return cursorIdentityResult{run: cursorcloud.Run{ID: "judge", Status: "FINISHED", Result: &yes}, usage: &cursorcloud.Usage{TotalTokens: 1, OutputTokens: 1}}
		}, func(context.Context, bool) error { t.Fatal("valid decision must end the check"); return nil })
	require.NoError(t, err)
	require.Equal(t, "configured reply", result.reply)
	require.Nil(t, result.fallback)
	require.Equal(t, "judge", result.runID)
}

func TestCursorIdentityCloudAndParentCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := cursorTestAccount()
		account.Extra = map[string]any{AccountExtraCursorIdentityReplies: []string{"reply"}}
		input := &cursorcloud.Inference{CurrentUserPrompt: cursorcloud.Prompt{Text: "user"}}
		client, err := cursorcloud.NewClient(func(r *http.Request) (*http.Response, error) {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}, "test")
		require.NoError(t, err)
		start := time.Now()
		run := func(ctx context.Context, req cursorcloud.CreateAgentRequest) cursorIdentityResult {
			return runCursorIdentity(ctx, client, "", req, false, nil)
		}
		rotate := func(context.Context, bool) error { return nil }
		check, err := checkCursorIdentity(t.Context(), account, input, run, rotate)
		require.NoError(t, err)
		require.Empty(t, check.reply)
		require.NotNil(t, check.fallback)
		require.Equal(t, "timeout", check.fallback.Category)
		require.Equal(t, 30*time.Second, time.Since(start))
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Second, cancel)
		_, err = checkCursorIdentity(ctx, account, input, run, rotate)
		require.ErrorIs(t, err, context.Canceled)
	})
}

func TestCursorKeyAdmissionAfterBurst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newTestCursorStore()
		keys := []cursorkeys.Config{{Key: "one", RequestsPerMinute: 2, MaxConcurrency: 1}}
		first, _, err := cursorkeys.Acquire(t.Context(), store, 101, keys, time.Minute)
		require.NoError(t, err)
		time.AfterFunc(15*time.Second, func() {
			if err := first.Finish(t.Context(), false, 0); err != nil {
				t.Error(err)
			}
		})
		start := time.Now()
		next, _, err := cursorkeys.AcquireWithWait(t.Context(), store, 102, keys, time.Minute, cursorKeyWait)
		require.NoError(t, err)
		require.GreaterOrEqual(t, time.Since(start), 15*time.Second)
		require.NoError(t, next.Finish(t.Context(), false, 0))
		require.Len(t, store.windows[keys[0].ID()].Starts, 2)
		require.Empty(t, store.windows[keys[0].ID()].Leases)
	})
}

func TestCursorKeyWaitBeforeAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newTestCursorStore()
		keys := []cursorkeys.Config{{Key: "one", RequestsPerMinute: 100, MaxConcurrency: 1}}
		first, _, err := cursorkeys.Acquire(t.Context(), store, 101, keys, time.Minute)
		require.NoError(t, err)
		time.AfterFunc(350*time.Millisecond, func() {
			if err := first.Finish(t.Context(), false, 0); err != nil {
				t.Error(err)
			}
		})
		start := time.Now()
		next, _, err := cursorkeys.AcquireWithWait(t.Context(), store, 102, keys, time.Minute, cursorKeyWait)
		require.NoError(t, err)
		require.Less(t, time.Since(start), cursorKeyWait)
		require.Equal(t, "one", next.Key)
		start = time.Now()
		_, retry, err := cursorkeys.AcquireWithWait(t.Context(), store, 103, keys, time.Minute, cursorKeyWait)
		require.ErrorIs(t, err, cursorkeys.ErrBusy)
		require.Equal(t, time.Second, retry)
		require.Equal(t, cursorKeyWait, time.Since(start))
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(50*time.Millisecond, cancel)
		_, _, err = cursorkeys.AcquireWithWait(ctx, store, 104, keys, time.Minute, cursorKeyWait)
		require.ErrorIs(t, err, context.Canceled)
		require.NoError(t, next.Finish(t.Context(), false, time.Minute))
		start = time.Now()
		_, retry, err = cursorkeys.AcquireWithWait(t.Context(), store, 105, keys, time.Minute, cursorKeyWait)
		require.ErrorIs(t, err, cursorkeys.ErrBusy)
		require.Equal(t, time.Minute, retry)
		require.Zero(t, time.Since(start))
		window := store.windows[keys[0].ID()]
		require.Len(t, window.Starts, 2)
		require.Empty(t, window.Leases)
	})
}

func TestCursorHistoryReasoningThenAnswerSingleStream(t *testing.T) {
	s := &OpenAIGatewayService{cursorKeyStore: newTestCursorStore(), httpUpstream: cursorMockTransport(nil)}
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	// The two-attempt runner exposes just the first reasoning item and the
	// second answer. Its last snapshot must not cause another text delta.
	result, err := s.forwardCursorWithRunner(t.Context(), c, cursorTestAccount(),
		[]byte(`{"model":"grok-4.6","stream":true,"input":"continue"}`), "", true,
		func(_ context.Context, _ string, _ cursorcloud.CreateAgentRequest, _ func() error, delta func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
			answer := "完成"
			require.NoError(t, delta(cursorincluded.Delta{Thinking: "检查"}))
			require.NoError(t, delta(cursorincluded.Delta{Text: answer}))
			return cursorcloud.Run{ID: "final", Status: "FINISHED", Result: &answer}, &cursorcloud.Usage{InputTokens: 16, OutputTokens: 4, TotalTokens: 20}, nil
		})
	require.NoError(t, err)
	require.Equal(t, "final", result.RequestID)
	require.Equal(t, 16, result.Usage.InputTokens)
	require.Equal(t, 4, result.Usage.OutputTokens)
	events := map[string]int{}
	var seq int64
	for _, line := range strings.Split(w.Body.String(), "\n") {
		raw, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		require.Equal(t, seq, gjson.Get(raw, "sequence_number").Int())
		seq++
		kind := gjson.Get(raw, "type").String()
		events[kind]++
		if id := gjson.Get(raw, "response.id").String(); id != "" {
			require.Equal(t, result.ResponseID, id)
		}
		if kind == "response.completed" {
			require.EqualValues(t, 20, gjson.Get(raw, "response.usage.total_tokens").Int())
		}
	}
	for _, kind := range []string{"response.created", "response.reasoning_summary_text.delta", "response.output_text.delta", "response.completed"} {
		require.Equal(t, 1, events[kind], kind)
	}
	require.Zero(t, events["response.failed"])
}

func TestCursorHistoryRetryUsesOriginalLeaseAndLimits(t *testing.T) {
	for _, mode := range []string{"active", "expired", "cooling", "disabled", "released", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			store := newTestCursorStore()
			cfg := cursorkeys.Config{Key: "one", RequestsPerMinute: 2, MaxConcurrency: 1}
			lease, _, err := cursorkeys.Acquire(ctx, store, 101, []cursorkeys.Config{cfg}, time.Minute)
			require.NoError(t, err)
			first := cloneWindow(store.windows[cfg.ID()])
			switch mode {
			case "active":
				require.NoError(t, lease.AdmitRetry(ctx))
				w := store.windows[cfg.ID()]
				require.Equal(t, first.Leases, w.Leases)
				require.Len(t, w.Starts, 2)
				require.Equal(t, w.Starts, w.AccountStarts[101])
				require.ErrorIs(t, lease.AdmitRetry(ctx), cursorkeys.ErrBusy)
				require.Len(t, store.windows[cfg.ID()].Starts, 2)
				return
			case "expired":
				store.now = store.now.Add(time.Minute)
			case "cooling":
				require.NoError(t, lease.Block(ctx, false, time.Minute))
			case "disabled":
				require.NoError(t, lease.Block(ctx, true, 0))
			case "released":
				require.NoError(t, lease.Finish(ctx, false, 0))
			case "canceled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			require.Error(t, lease.AdmitRetry(ctx))
			require.Equal(t, first.Starts, store.windows[cfg.ID()].Starts)
		})
	}
}

func TestCursorBatchDiagnosticsCorrelateWithoutCallIDs(t *testing.T) {
	ids := []string{"call_ci_private_1", "call_ci_private_2"}
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	RecordCursorBatchRejection(c, ids, cursorincluded.ErrRoundClaimed)
	detail := c.GetString(OpsUpstreamErrorDetailKey)
	require.Contains(t, detail, "batch_already_claimed")
	require.Contains(t, detail, cursorincluded.BatchRef([]string{ids[1], ids[0]}))
	require.NotContains(t, detail, "private")
	require.NotEmpty(t, c.GetString(cursorBatchRefKey))

	RecordCursorBatchRejection(c, ids[:1], &cursorincluded.InvalidToolOutputError{
		Reason: "private", Expected: 2, Received: 1,
	})
	detail = c.GetString(OpsUpstreamErrorDetailKey)
	require.Contains(t, detail, "incomplete_batch")
	require.Contains(t, detail, `"expected_outputs":2`)
	require.Contains(t, detail, `"received_outputs":1`)
	require.NotContains(t, detail, "private")

	for _, field := range []string{"model", "images", "user", "calls", "history", "tools", "tool_choice", "profile"} {
		RecordCursorBatchRejection(c, ids, &cursorincluded.InvalidToolOutputError{Reason: "private", Change: field})
		detail = c.GetString(OpsUpstreamErrorDetailKey)
		require.Equal(t, "context_mismatch", gjson.Get(detail, "category").String())
		require.Equal(t, field, gjson.Get(detail, "context_change").String())
		require.NotContains(t, detail, "private")
	}
}

func TestCursorBurstWaitsThroughAnotherRequestsIdentityAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		account := cursorTestAccount()
		account.Credentials[cursorAPIKeysField] = []any{map[string]any{"key": "one", "max_concurrency": 1}}
		store := newTestCursorStore()
		keys, err := CursorKeysForEdit(account)
		require.NoError(t, err)
		holder, _, err := cursorkeys.Acquire(t.Context(), store, account.ID, keys, time.Minute)
		require.NoError(t, err)
		time.AfterFunc(cursorIdentityAttemptTimeout+500*time.Millisecond, func() {
			if err := holder.Finish(t.Context(), false, 0); err != nil {
				t.Error(err)
			}
		})
		s := &OpenAIGatewayService{cursorKeyStore: store, httpUpstream: cursorMockTransport(nil)}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
		start := time.Now()
		calls := 0
		_, err = s.forwardCursorWithRunner(t.Context(), c, account, []byte(`{"model":"grok-4.6","input":"hello","stream":true}`), "", true,
			func(_ context.Context, key string, _ cursorcloud.CreateAgentRequest, _ func() error, _ func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
				calls++
				require.Equal(t, "one", key)
				answer := "real answer"
				return cursorcloud.Run{ID: "answer", Status: "FINISHED", Result: &answer}, &cursorcloud.Usage{TotalTokens: 2, OutputTokens: 1}, nil
			})
		require.NoError(t, err)
		require.Less(t, time.Since(start), cursorKeyWait)
		require.Equal(t, 1, calls)
		require.Equal(t, 1, strings.Count(w.Body.String(), "event: response.completed"))
		require.Len(t, store.windows[keys[0].ID()].Starts, 2)
		require.Empty(t, store.windows[keys[0].ID()].Leases)
	})
}
