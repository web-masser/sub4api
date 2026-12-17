package cursorincluded

import (
	"context"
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

func historyRequest(t *testing.T, responses bool) cursorcloud.CreateAgentRequest {
	t.Helper()
	const common = `{"model":"grok-4.6","stream":true,"tools":[{"type":"function","name":"lookup"}],`
	body := common + `"messages":[
		{"role":"user","content":"question"},
		{"role":"assistant","tool_calls":[{"id":"call_ci_old_lookup","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"call_ci_old_lookup","content":"real-result-37"}]}`
	if responses {
		body = common + `"input":[
			{"role":"user","content":"question"},
			{"type":"function_call","call_id":"call_ci_old_lookup","name":"lookup","arguments":"{}"},
			{"type":"function_call_output","call_id":"call_ci_old_lookup","output":"real-result-37"}]}`
	}
	in, err := cursorcloud.ParseInference([]byte(body), responses, "grok-4.6")
	require.NoError(t, err)
	in.Agent.CallerKeyID, in.Agent.CallerAccountID = 71, 51
	return in.Agent
}

// Check the actual bridge envelopes, not just a flag on the Go request.
func historyBridge(t *testing.T, sends *int) bridgeEndpoint {
	t.Helper()
	return bridgeEndpoint{url: "http://bridge.invalid", http: &http.Client{Transport: cursorTurnTransport(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch {
		case strings.HasSuffix(req.URL.Path, "/CreateAgent"):
			raw, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.Equal(t, "[]", gjson.GetBytes(raw, "options.tools.names").Raw)
			require.False(t, gjson.GetBytes(raw, "options.local.customTools").Exists())
			w.WriteString(`{"agentId":"history-only"}`)
		case strings.HasSuffix(req.URL.Path, "/Send"):
			(*sends)++
			n, _, err := readConnectFrames(req.Body, func(frame []byte) error {
				text := gjson.GetBytes(frame, "message.text").String()
				require.Contains(t, text, "question")
				require.Equal(t, 1, strings.Count(text, "real-result-37"))
				require.Contains(t, text, "Do not repeat")
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, 1, n)
			writeFrame(w, 0, []byte(`{"result":{"runId":"history","status":"FINISHED","text":"continued","usage":{"inputTokens":5,"outputTokens":1,"totalTokens":6}}}`))
			writeFrame(w, 2, []byte(`{}`))
		default:
			w.WriteString(`{}`)
		}
		return w.Result(), nil
	})}}
}

func TestCursorIncludedMissingBatchContinuesAsIsolatedHistory(t *testing.T) {
	for _, responses := range []bool{true, false} {
		store := &testRoundStore{}
		ctx := WithRoundStore(t.Context(), store)
		req := historyRequest(t, responses)
		ids := []string{"call_ci_old_lookup"}
		_, err := LookupCheckpoint(ctx, store, 71, ids)
		require.ErrorIs(t, err, ErrRoundMissing)
		for _, modify := range []func(*cursorcloud.CreateAgentRequest){
			func(q *cursorcloud.CreateAgentRequest) { q.HasUserHistory = false },
			func(q *cursorcloud.CreateAgentRequest) { q.ToolOutputCalls = nil },
			func(q *cursorcloud.CreateAgentRequest) { q.ToolOutputCalls[0].ID = "call_ci_another" },
			func(q *cursorcloud.CreateAgentRequest) { q.ToolOutputs["call_ci_extra"] = "other" },
			func(q *cursorcloud.CreateAgentRequest) { q.CallerKeyID = 0 },
		} {
			bad := historyRequest(t, responses)
			modify(&bad)
			_, err := DetachedHistory(store, bad)
			require.ErrorIs(t, err, ErrInvalidToolOutput)
		}
		cp, err := DetachedHistory(store, req)
		require.NoError(t, err)
		key, err := cp.Key(req, []string{"one", "other"})
		require.NoError(t, err)
		require.Empty(t, key)
		var sends int
		ep := historyBridge(t, &sends)
		runCtx := WithCheckpoint(ctx, cp, nil)
		var streamed string
		run, usage, err := runAt(runCtx, ep, "one", req, nil, func(d Delta) error {
			streamed += d.Text
			return nil
		})
		require.NoError(t, err)
		require.Equal(t, "continued", streamed)
		require.Equal(t, "continued", *run.Result)
		require.Equal(t, 6, usage.TotalTokens)
		require.Empty(t, run.ToolCalls)
		_, _, err = runAt(runCtx, ep, "one", req, nil, nil)
		require.ErrorIs(t, err, ErrRoundClaimed)
		_, err = LookupCheckpoint(ctx, store, 71, ids)
		require.ErrorIs(t, err, ErrRoundClaimed)
		require.Equal(t, 1, sends)
	}
}

func TestCursorIncludedTimeoutThenSameClientRetry(t *testing.T) {
	for _, mode := range []string{"timeout", "disconnect", "write_failure"} {
		t.Run(mode, func(t *testing.T) {
			testCursorClaimedRetry(t, mode)
		})
	}
}

func testCursorClaimedRetry(t *testing.T, mode string) {
	synctest.Test(t, func(t *testing.T) {
		store := &testRoundStore{}
		ctx := WithRoundStore(t.Context(), store)
		req := historyRequest(t, true)
		initial := req
		initial.Prompt.Text = "USER:\nquestion"
		initial.ToolOutputs, initial.ToolOutputCalls = nil, nil
		profile, err := toolProfile(initial)
		require.NoError(t, err)
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		r := &toolRun{
			ctx: runCtx, cancel: cancel, events: make(chan turnEvent, 1), profile: profile,
			callerKeyID: 71, callerAccountID: 51, owner: credentialOwner("original", req), credential: cursorCredentialHash("original"),
		}
		call := &clientCall{wire: req.ToolOutputCalls[0], reply: make(chan string, 1)}
		r.events <- turnEvent{call: call}
		_, _, err = r.next(ctx, initial, nil, nil)
		require.NoError(t, err)
		ids := []string{call.wire.ID}
		cp, err := LookupCheckpoint(ctx, store, 71, ids)
		require.NoError(t, err)
		key, err := cp.Key(req, []string{"original"})
		require.NoError(t, err)
		r.events <- turnEvent{delta: Delta{Thinking: "partial"}}
		deadline, stop := context.WithTimeout(ctx, 2865*time.Millisecond)
		defer stop()
		var sends, deltas int
		ep := historyBridge(t, &sends)
		_, _, err = runAt(WithCheckpoint(deadline, cp, nil), ep, key, req, nil, func(d Delta) error {
			deltas++
			if mode == "disconnect" {
				stop()
			}
			if mode == "write_failure" {
				return io.ErrClosedPipe
			}
			return nil
		})
		require.ErrorIs(t, err, map[string]error{"timeout": context.DeadlineExceeded, "disconnect": context.Canceled, "write_failure": io.ErrClosedPipe}[mode])
		require.Equal(t, 1, deltas)
		require.Zero(t, sends, "never replay a partially delivered turn automatically")
		require.Equal(t, "real-result-37", <-call.reply)
		require.NotContains(t, store.value, "real-result-37")
		time.Sleep(4 * time.Second)
		_, err = LookupCheckpoint(ctx, store, 72, ids)
		require.ErrorIs(t, err, ErrInvalidToolOutput)
		retry, err := LookupCheckpoint(ctx, store, 71, ids)
		require.NoError(t, err)
		require.Equal(t, mode != "timeout", retry.record.HistoryFinal)
		edited := historyRequest(t, true)
		edited.ToolOutputs[ids[0]] = "edited"
		_, err = retry.Key(edited, []string{"original"})
		require.ErrorIs(t, err, ErrInvalidToolOutput)
		edited = historyRequest(t, true)
		edited.Prompt.Text += "\n\nUSER:\nother task"
		_, err = retry.Key(edited, []string{"original"})
		require.ErrorIs(t, err, ErrInvalidToolOutput)
		key, err = retry.Key(req, []string{"original"})
		require.NoError(t, err)
		last, _, err := runAt(WithCheckpoint(ctx, retry, nil), ep, key, req, nil, nil)
		require.NoError(t, err)
		require.Equal(t, "continued", *last.Result)
		require.Equal(t, 1, sends)
		require.Empty(t, call.reply)
		_, err = LookupCheckpoint(ctx, store, 71, ids)
		require.ErrorIs(t, err, ErrRoundClaimed)
	})
}

func TestCursorIncludedIdentityLongStreamKeepsTerminalDiagnostic(t *testing.T) {
	var stream sdkStream
	frame := []byte(`{"interactionUpdate":{"type":"thinking-delta","update":{"text":"xy"}}}`)
	for range 71079 {
		stream.accept(frame)
	}
	stream.accept([]byte(`{"result":{"status":"ERROR","errorCode":"internal"}}`))
	_, _, _, _, _, err := stream.finish()
	failure, ok := cursorcloud.IncludedFailureOf(err)
	require.True(t, ok)
	require.Equal(t, "sdk_internal", failure.Category)
	require.Equal(t, 71080, failure.Frames)
}

func TestCursorIncludedBridgeWaitHonorsIdentityCancellation(t *testing.T) {
	bridgeGate <- struct{}{}
	defer func() { <-bridgeGate }()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := ensureBridge(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

// Exercise the gap between the scheduler's read-only lookup and actual
// delivery. The live callback may expire while the request waits for a key.
func TestCursorIncludedLongToolCanRecoverOnOriginalGateway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &testRoundStore{}
		ctx := WithRoundStore(t.Context(), store)
		req := cursorcloud.CreateAgentRequest{
			CallerKeyID: 71, CallerAccountID: 51,
			Prompt: cursorcloud.Prompt{Text: "USER:\noriginal"},
			Model:  &cursorcloud.ModelSelection{ID: "grok-4.6"},
			Tools:  []cursorcloud.ClientTool{{Name: "lookup"}},
		}
		profile, err := toolProfile(req)
		require.NoError(t, err)
		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		r := &toolRun{
			ctx: runCtx, cancel: cancel, events: make(chan turnEvent, 1), profile: profile,
			callerKeyID: 71, callerAccountID: 51, owner: credentialOwner("original", req), credential: cursorCredentialHash("original"),
		}
		id := clientCallPrefix + processInstanceTag + "_slow"
		call := &clientCall{wire: cursorcloud.ToolCall{ID: id, Name: "lookup", Arguments: "{}"}, reply: make(chan string, 1)}
		r.events <- turnEvent{call: call}
		_, _, err = r.next(ctx, req, nil, nil)
		require.NoError(t, err)
		req.Prompt.Text += "\n\nASSISTANT:\ntool_call lookup id=" + id + " arguments={}\n\nTOOL id=" + id + ":\nreturned value"
		req.ToolOutputCalls = []cursorcloud.ToolCall{call.wire}
		req.ToolOutputs = map[string]string{id: "returned value"}
		time.Sleep(toolReplyTTL - time.Second)
		cp, err := LookupCheckpoint(ctx, store, 71, []string{id})
		require.NoError(t, err)
		key, err := cp.Key(req, []string{"other", "original"})
		require.NoError(t, err)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		require.ErrorIs(t, runCtx.Err(), context.Canceled)
		require.Equal(t, toolReplyTTL, store.ttl)
		store.value = "" // the Redis record also expired during admission

		incomplete := req
		incomplete.ToolOutputCalls = nil
		_, err = cp.Key(incomplete, []string{key})
		require.ErrorIs(t, err, ErrInvalidToolOutput)
		edited := req
		edited.ToolOutputCalls = []cursorcloud.ToolCall{{ID: id, Name: "lookup", Arguments: `{"changed":true}`}}
		_, err = cp.Key(edited, []string{key})
		require.ErrorIs(t, err, ErrInvalidToolOutput)
		_, err = cp.Key(req, []string{"other"})
		require.ErrorIs(t, err, ErrInvalidToolOutput)
		_, err = cp.Key(req, []string{key})
		require.NoError(t, err)
		recovered, err := cp.claim(ctx, &req, nil)
		require.NoError(t, err)
		require.True(t, recovered)
		require.Empty(t, call.reply)
		require.Empty(t, req.ToolOutputs)
		require.Contains(t, req.Prompt.Text, "returned value")
		_, err = LookupCheckpoint(ctx, store, 71, []string{id})
		require.ErrorIs(t, err, ErrInvalidToolOutput)
	})
}

func TestCursorIncludedBridgeLosesCallbackBeforeReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &testRoundStore{}
		ctx := WithRoundStore(t.Context(), store)
		callbackCtx, disconnect := context.WithCancel(ctx)
		defer disconnect()
		var sends int
		ep := bridgeEndpoint{url: "http://bridge.invalid", http: &http.Client{Transport: cursorTurnTransport(func(req *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			switch {
			case strings.HasSuffix(req.URL.Path, "/CreateAgent"):
				w.WriteString(`{"agentId":"lost-callback"}`)
			case strings.HasSuffix(req.URL.Path, "/Send"):
				sends++
				if sends == 1 {
					v, _ := activeAgents.Load("lost-callback")
					_, err := v.(*toolRun).invoke(callbackCtx, "lookup", "{}")
					if err == nil {
						t.Error("a disconnected callback received a result")
					}
					return nil, context.Canceled
				}
				writeFrame(w, 0, []byte(`{"result":{"status":"FINISHED","text":"done","usage":{"inputTokens":5,"outputTokens":1,"totalTokens":6}}}`))
				writeFrame(w, 2, []byte(`{}`))
			default:
				w.WriteString(`{}`)
			}
			return w.Result(), nil
		})}}
		req := cursorcloud.CreateAgentRequest{
			CallerKeyID: 71, CallerAccountID: 51,
			Prompt: cursorcloud.Prompt{Text: "USER:\nquestion"},
			Model:  &cursorcloud.ModelSelection{ID: "grok-4.6"},
			Tools:  []cursorcloud.ClientTool{{Name: "lookup"}},
		}
		first, _, err := runAt(ctx, ep, "test", req, nil, nil)
		require.NoError(t, err)
		require.Len(t, first.ToolCalls, 1)
		id := first.ToolCalls[0].ID
		disconnect()
		synctest.Wait()
		req.ToolOutputs = map[string]string{id: "answer"}
		req.ToolOutputCalls = first.ToolCalls
		req.Prompt.Text += "\n\nASSISTANT:\ntool_call lookup id=" + id + " arguments={}\n\nTOOL id=" + id + ":\nanswer"
		cp, err := LookupCheckpoint(ctx, store, 71, []string{id})
		require.NoError(t, err)
		key, err := cp.Key(req, []string{"test"})
		require.NoError(t, err)
		var recovered bool
		admission := WithCheckpoint(ctx, cp, &CheckpointObserver{Accepted: func(restored bool) { recovered = restored }})
		last, _, err := runAt(admission, ep, key, req, nil, nil)
		require.NoError(t, err)
		require.True(t, recovered)
		require.Equal(t, "done", *last.Result)
		require.Equal(t, 2, sends)
	})
}
