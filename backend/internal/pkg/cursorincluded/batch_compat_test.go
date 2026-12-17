package cursorincluded

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/stretchr/testify/require"
)

// Exercise the actual callback queue and both consumers of the OpenAI
// history: account pinning and the subsequent inference request.
func TestCursorIncludedToolBatchCompatibility(t *testing.T) {
	for _, responses := range []bool{true, false} {
		for _, parallel := range []string{"", "false", "true"} {
			t.Run(fmt.Sprintf("responses=%v/parallel=%s", responses, parallel), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					testToolBatchCompatibility(t, responses, parallel)
				})
			})
		}
	}
}

func testToolBatchCompatibility(t *testing.T, responses bool, parallel string) {
	field := "messages"
	if responses {
		field = "input"
	}
	option := ""
	if parallel != "" {
		option = `"parallel_tool_calls":` + parallel + ","
	}
	history := `{"role":"user","content":"check both"}`
	parse := func(want []string) cursorcloud.CreateAgentRequest {
		t.Helper()
		body := []byte(fmt.Sprintf(`{"model":"grok-4.6","stream":true,%s"tools":[{"type":"function","name":"lookup"}],"%s":[%s]}`, option, field, history))
		ids, err := cursorcloud.PendingToolOutputCallIDs(body, responses)
		require.NoError(t, err)
		require.Equal(t, want, ids)
		input, err := cursorcloud.ParseInference(body, responses, "grok-4.6")
		require.NoError(t, err)
		require.Len(t, input.Agent.ToolOutputs, len(want))
		require.Len(t, input.Agent.ToolOutputCalls, len(want))
		input.Agent.CallerKeyID, input.Agent.CallerAccountID = 71, 51
		return input.Agent
	}
	store := &testRoundStore{}
	ctx := WithRoundStore(t.Context(), store)
	const count = 36 // more callbacks than the 32 buffered SDK events
	const agent = "single-result-client"
	var sends int
	callbackCtx, stop := context.WithCancel(ctx)
	ep := bridgeEndpoint{url: "http://bridge.invalid", http: &http.Client{Transport: cursorTurnTransport(func(request *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch {
		case strings.HasSuffix(request.URL.Path, "/CreateAgent"):
			w.WriteString(`{"agentId":"` + agent + `"}`)
		case strings.HasSuffix(request.URL.Path, "/Send"):
			sends++
			v, _ := activeAgents.Load(agent)
			var wg sync.WaitGroup
			for i := range count {
				wg.Add(1)
				go func() {
					defer wg.Done()
					args := fmt.Sprintf(`{"i":%d}`, i)
					reply, err := v.(*toolRun).invoke(callbackCtx, "lookup", args)
					if callbackCtx.Err() == nil && (err != nil || reply != "result-"+args) {
						t.Errorf("callback %d received %q: %v", i, reply, err)
					}
				}()
			}
			wg.Wait()
			writeFrame(w, 0, []byte(`{"result":{"runId":"finish","status":"FINISHED","text":"all done","usage":{"inputTokens":5,"outputTokens":1,"totalTokens":6}}}`))
			writeFrame(w, 2, []byte(`{}`))
		default:
			w.WriteString(`{}`)
		}
		return w.Result(), nil
	})}}
	defer func() {
		stop()
		synctest.Wait()
		issuedCalls.Lock()
		defer issuedCalls.Unlock()
		for _, b := range issuedCalls.byID {
			if b.run.callerKeyID == 71 {
				b.removeLocked()
				b.run.cancel()
			}
		}
	}()
	var text strings.Builder
	stream := func(d Delta) error { text.WriteString(d.Text); return nil }
	run, usage, err := runAt(ctx, ep, "original", parse(nil), nil, stream)
	require.NoError(t, err)
	seen := make(map[string]bool)
	start := time.Now()
	for range count {
		if len(run.ToolCalls) != 1 {
			t.Fatalf("client can only return one result, got %d calls in a single turn", len(run.ToolCalls))
		}
		call := run.ToolCalls[0]
		// Let the cumulative client time exceed both the 9m reply window
		// and 10m active-turn deadline, without exceeding either per turn.
		time.Sleep(20 * time.Second)
		require.NotEmpty(t, call.ID)
		require.False(t, seen[call.ID])
		seen[call.ID] = true
		output := "result-" + call.Arguments
		if responses {
			history += fmt.Sprintf(`,{"type":"function_call","call_id":%q,"name":"lookup","arguments":%q},
				{"type":"function_call_output","call_id":%q,"output":%q}`, call.ID, call.Arguments, call.ID, output)
		} else {
			history += fmt.Sprintf(`,{"role":"assistant","tool_calls":[{"id":%q,"type":"function","function":{"name":"lookup","arguments":%q}}]},
				{"role":"tool","tool_call_id":%q,"content":%q}`, call.ID, call.Arguments, call.ID, output)
		}
		ids := []string{call.ID}
		req := parse(ids)
		account, found, err := ContinuationAccountID(71, ids)
		require.NoError(t, err)
		require.True(t, found)
		require.EqualValues(t, 51, account)
		cp, err := LookupCheckpoint(ctx, store, 71, ids)
		require.NoError(t, err)
		require.Equal(t, cp.record.Calls, callDigest(req.ToolOutputCalls))
		key, err := cp.Key(req, []string{"other", "original"})
		require.NoError(t, err)
		require.Equal(t, "original", key)
		admit := WithCheckpoint(ctx, cp, &CheckpointObserver{Accepted: func(recovered bool) { require.False(t, recovered) }})
		run, usage, err = runAt(admit, ep, key, req, nil, stream)
		require.NoError(t, err)
	}
	require.Greater(t, time.Since(start), toolRunTTL)
	require.Empty(t, run.ToolCalls)
	require.Equal(t, "all done", text.String())
	require.Equal(t, "all done", *run.Result)
	require.Equal(t, 6, usage.TotalTokens)
	require.Equal(t, 1, sends)
	require.Equal(t, "claimed", store.value)
}

func TestCursorIncludedParallelBatchBoundaries(t *testing.T) {
	store := &testRoundStore{}
	ctx := t.Context()
	prefix := cursorcloud.ParallelCallPrefix(processInstanceTag, 2)
	a, b := prefix+rand.Text(), prefix+rand.Text()
	other := cursorcloud.ParallelCallPrefix(processInstanceTag, 2) + rand.Text()
	for _, invalid := range [][]string{{a}, {a, a}, {a, other}, {a, "call_ci_legacy"}, {a, "provider_call"}} {
		_, err := LookupCheckpoint(ctx, store, 71, invalid)
		require.ErrorIs(t, err, ErrInvalidToolOutput)
		require.NotErrorIs(t, err, ErrRoundMissing)
	}
	req := historyRequest(t, true)
	req.ToolOutputCalls[0].ID = a
	req.ToolOutputs = map[string]string{a: "first"}
	_, err := DetachedHistory(store, req)
	require.ErrorIs(t, err, ErrInvalidToolOutput)
	require.NotErrorIs(t, err, ErrRoundMissing)
	req.ToolOutputCalls = append(req.ToolOutputCalls, cursorcloud.ToolCall{ID: b, Name: "lookup", Arguments: "{}"})
	req.ToolOutputs[b] = "second"
	_, err = LookupCheckpoint(ctx, store, 71, []string{b, a})
	require.ErrorIs(t, err, ErrRoundMissing)
	_, err = DetachedHistory(store, req)
	require.NoError(t, err)
}
