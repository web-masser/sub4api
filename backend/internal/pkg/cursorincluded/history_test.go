package cursorincluded

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const historyInternal = `{"result":{"runId":"failed","status":"ERROR","errorCode":"internal","text":"private diagnostic","usage":{"inputTokens":11,"outputTokens":3,"totalTokens":14}}}`
const historyFinished = `{"result":{"runId":"final","status":"FINISHED","text":"answer","usage":{"inputTokens":5,"outputTokens":1,"totalTokens":6}}}`
const historyThinking = `{"interactionUpdate":{"type":"thinking-delta","update":{"text":"xy"}}}`
const historyPartial = `{"interactionUpdate":{"type":"text-delta","update":{"text":"partial"}}}`

func scriptedHistory(t *testing.T, sends *int, send func(int, http.ResponseWriter)) bridgeEndpoint {
	t.Helper()
	return bridgeEndpoint{url: "http://bridge.invalid", http: &http.Client{Transport: cursorTurnTransport(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch {
		case strings.HasSuffix(req.URL.Path, "/CreateAgent"):
			raw, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, "[]", gjson.GetBytes(raw, "options.tools.names").Raw)
			require.False(t, gjson.GetBytes(raw, "options.local.customTools").Exists())
			require.Equal(t, "original", gjson.GetBytes(raw, "options.apiKey").String())
			w.WriteString(`{"agentId":"test-history"}`)
		case strings.HasSuffix(req.URL.Path, "/Send"):
			(*sends)++
			n, _, err := readConnectFrames(req.Body, func(frame []byte) error {
				text := gjson.GetBytes(frame, "message.text").String()
				require.Contains(t, text, "question")
				require.Equal(t, 1, strings.Count(text, "real-result-37"))
				require.NotContains(t, text, "partial")
				require.Contains(t, text, "Do not repeat")
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, 1, n)
			send(*sends, w)
			writeFrame(w, 2, []byte(`{}`))
		default:
			w.WriteString(`{}`)
		}
		return w.Result(), nil
	})}}
}

func TestCursorHistoryInternalRetry(t *testing.T) {
	for _, mode := range []string{"thinking", "no_delta", "nonstream_partial"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := &testRoundStore{}
				req := historyRequest(t, mode != "nonstream_partial")
				cp, err := DetachedHistory(store, req)
				require.NoError(t, err)
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
				defer cancel()
				start := time.Now()
				var sends, admissions, thinking int
				var text string
				observer := &CheckpointObserver{AdmitRetry: func(admit context.Context) bool {
					require.NoError(t, admit.Err())
					admissions++
					_, err := LookupCheckpoint(ctx, store, 71, []string{"call_ci_old_lookup"})
					require.ErrorIs(t, err, ErrRoundClaimed)
					return true
				}}
				ep := scriptedHistory(t, &sends, func(attempt int, w http.ResponseWriter) {
					if attempt == 1 {
						time.Sleep(53907 * time.Millisecond)
						switch mode {
						case "thinking":
							for range 20756 {
								writeFrame(w, 0, []byte(historyThinking))
							}
						case "nonstream_partial":
							writeFrame(w, 0, []byte(historyPartial))
						}
						writeFrame(w, 0, []byte(historyInternal))
						return
					}
					writeFrame(w, 0, []byte(`{"interactionUpdate":{"type":"thinking-delta","update":{"text":"second"}}}`))
					writeFrame(w, 0, []byte(historyFinished))
				})
				var delta func(Delta) error
				if mode != "nonstream_partial" {
					delta = func(d Delta) error {
						if d.Thinking != "" {
							thinking++
							if mode == "thinking" {
								require.Equal(t, "xy", d.Thinking)
							}
						}
						text += d.Text
						return nil
					}
				}
				run, usage, err := runAt(WithCheckpoint(ctx, cp, observer), ep, "original", req, nil, delta)
				require.NoError(t, err)
				require.Equal(t, "final", run.ID)
				require.Equal(t, "answer", *run.Result)
				require.Equal(t, 20, usage.TotalTokens)
				require.Equal(t, 4, usage.OutputTokens)
				require.Equal(t, 2, sends)
				require.Equal(t, 1, admissions)
				require.Equal(t, 2, observer.History.Attempts)
				require.False(t, observer.History.RetryAvailable)
				require.Equal(t, 53907*time.Millisecond, time.Since(start))
				if mode == "thinking" {
					require.Equal(t, 20757, observer.History.FirstFrames)
					require.Positive(t, thinking)
				}
				if delta != nil {
					require.Equal(t, "answer", text)
				}
				_, err = LookupCheckpoint(ctx, store, 71, []string{"call_ci_old_lookup"})
				require.ErrorIs(t, err, ErrRoundClaimed)
			})
		})
	}
}

func TestCursorHistoryOneFinalClaim(t *testing.T) {
	for _, mode := range []string{"partial", "twice", "busy", "store_failure", "deadline_near"} {
		t.Run(mode, func(t *testing.T) {
			store := &testRoundStore{}
			ctx := t.Context()
			if mode == "deadline_near" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 4*time.Second)
				defer stop()
			}
			req := historyRequest(t, true)
			cp, err := DetachedHistory(store, req)
			require.NoError(t, err)
			ids := []string{req.ToolOutputCalls[0].ID}
			var sends, admissions int
			var streamed string
			ep := scriptedHistory(t, &sends, func(attempt int, w http.ResponseWriter) {
				if mode == "store_failure" {
					store.err = errors.New("unavailable")
				}
				if mode == "partial" && attempt == 1 {
					writeFrame(w, 0, []byte(historyPartial))
				}
				if mode == "partial" && attempt == 2 {
					writeFrame(w, 0, []byte(historyFinished))
					return
				}
				writeFrame(w, 0, []byte(historyInternal))
			})
			observer := &CheckpointObserver{AdmitRetry: func(context.Context) bool {
				admissions++
				return mode == "twice"
			}}
			_, u, err := runAt(WithCheckpoint(ctx, cp, observer), ep, "original", req, nil, func(d Delta) error {
				streamed += d.Text
				return nil
			})
			require.ErrorContains(t, err, "sdk_internal")
			require.Equal(t, sends*14, u.TotalTokens)
			if mode == "twice" {
				require.Equal(t, 2, sends)
			} else {
				require.Equal(t, 1, sends)
			}
			if mode == "partial" {
				require.Equal(t, "partial", streamed)
				require.Zero(t, admissions)
			} else {
				require.Empty(t, streamed)
			}
			if mode == "store_failure" {
				require.False(t, observer.History.RetryAvailable)
				require.True(t, observer.History.PublishFailed)
				require.Equal(t, "claimed", store.value)
				return
			}
			require.True(t, observer.History.RetryAvailable)
			for _, value := range []string{"real-result-37", "question", "original", ids[0], "partial"} {
				require.NotContains(t, store.value, value)
			}
			_, err = LookupCheckpoint(ctx, store, 72, ids)
			require.ErrorIs(t, err, ErrInvalidToolOutput)
			final, err := LookupCheckpoint(ctx, store, 71, ids)
			require.NoError(t, err)
			require.EqualValues(t, 51, final.AccountID())
			for _, edit := range []func(*cursorcloud.CreateAgentRequest){
				func(q *cursorcloud.CreateAgentRequest) { q.ToolOutputs[ids[0]] = "edited" },
				func(q *cursorcloud.CreateAgentRequest) { q.Prompt.Text += "changed" },
				func(q *cursorcloud.CreateAgentRequest) { q.Prompt.Images = []cursorcloud.Image{{Data: "other"}} },
				func(q *cursorcloud.CreateAgentRequest) { q.ToolOutputCalls[0].Arguments = `{"other":1}` },
				func(q *cursorcloud.CreateAgentRequest) { q.CallerAccountID++ },
				func(q *cursorcloud.CreateAgentRequest) { q.Model.ID = "grok-4.7" },
			} {
				bad := historyRequest(t, true)
				edit(&bad)
				_, err = final.Key(bad, []string{"original"})
				require.ErrorIs(t, err, ErrInvalidToolOutput)
			}
			_, err = final.Key(req, []string{"different"})
			require.ErrorIs(t, err, ErrInvalidToolOutput)
			key, err := final.Key(req, []string{"original"})
			require.NoError(t, err)
			before := sends
			last := &CheckpointObserver{AdmitRetry: func(context.Context) bool {
				t.Fatal("final client retry must never authorize a further Send")
				return true
			}}
			run, _, err := runAt(WithCheckpoint(ctx, final, last), ep, key, req, nil, nil)
			if mode == "partial" {
				require.NoError(t, err)
				require.Equal(t, "answer", *run.Result)
			} else {
				require.ErrorContains(t, err, "sdk_internal")
			}
			require.False(t, last.History.RetryAvailable)
			require.Equal(t, before+1, sends)
			_, err = LookupCheckpoint(ctx, store, 71, ids)
			require.ErrorIs(t, err, ErrRoundClaimed)
		})
	}
}

func TestCursorHistorySecondOutcomeIsAuthoritative(t *testing.T) {
	for _, tc := range []struct {
		name, first, second, category string
		total                         int
	}{
		{"first_unmetered", `{"result":{"status":"ERROR","errorCode":"internal"}}`, historyFinished, "", 6},
		{"second_unmetered", historyInternal, `{"result":{"status":"FINISHED","text":"answer"}}`, "usage_missing", 14},
		{"limited", historyInternal, `{"result":{"status":"ERROR","errorCode":"rate_limit_exceeded"}}`, "rate_limited", 14},
		{"exhausted", historyInternal, `{"result":{"status":"ERROR","errorCode":"insufficient_quota"}}`, "quota_exhausted", 14},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := historyRequest(t, true)
			store := &testRoundStore{}
			cp, err := DetachedHistory(store, req)
			require.NoError(t, err)
			var sends int
			ep := scriptedHistory(t, &sends, func(attempt int, w http.ResponseWriter) {
				writeFrame(w, 0, []byte([]string{tc.first, tc.second}[attempt-1]))
			})
			o := &CheckpointObserver{AdmitRetry: func(context.Context) bool { return true }}
			run, u, err := runAt(WithCheckpoint(t.Context(), cp, o), ep, "original", req, nil, nil)
			if tc.category == "" {
				require.NoError(t, err)
				require.Equal(t, "final", run.ID)
			} else {
				f, ok := cursorcloud.IncludedFailureOf(err)
				require.True(t, ok)
				require.Equal(t, tc.category, f.Category)
				require.Equal(t, "failed", run.ID, "keep the only metered request ID")
			}
			require.Equal(t, tc.total, u.TotalTokens)
			require.Equal(t, 2, sends)
			require.False(t, o.History.RetryAvailable)
			require.Equal(t, "claimed", store.value)
		})
	}
}

func TestCursorHistoryRefusesAmbiguousOrDeniedRetry(t *testing.T) {
	for _, mode := range []string{"unauthenticated", "resource_exhausted", "insufficient_quota", "permission_denied", "context_length_exceeded", "cancel", "trailer", "write_failure", "usage_missing"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			store := &testRoundStore{}
			req := historyRequest(t, true)
			cp, err := DetachedHistory(store, req)
			require.NoError(t, err)
			observer := &CheckpointObserver{AdmitRetry: func(context.Context) bool {
				t.Fatal("unsafe retry")
				return true
			}}
			var sends int
			ep := scriptedHistory(t, &sends, func(_ int, w http.ResponseWriter) {
				switch mode {
				case "cancel":
					cancel()
					writeFrame(w, 0, []byte(historyInternal))
				case "trailer":
					writeFrame(w, 0, []byte(historyInternal))
					writeFrame(w, 2, []byte(`{"error":{"code":"internal"}}`))
				case "write_failure":
					writeFrame(w, 0, []byte(historyThinking))
					writeFrame(w, 0, []byte(historyInternal))
				case "usage_missing":
					writeFrame(w, 0, []byte(`{"result":{"status":"FINISHED","text":"done"}}`))
				default:
					writeFrame(w, 0, []byte(`{"result":{"status":"ERROR","errorCode":"`+mode+`"}}`))
				}
			})
			_, _, err = runAt(WithCheckpoint(ctx, cp, observer), ep, "original", req, nil, func(Delta) error {
				if mode == "write_failure" {
					return io.ErrClosedPipe
				}
				return nil
			})
			require.Error(t, err)
			require.Equal(t, 1, sends)
			require.False(t, observer.History.RetryAvailable)
			require.Equal(t, "claimed", store.value)
		})
	}
}
