package cursorincluded

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/stretchr/testify/require"
)

type testRoundStore struct {
	id, value string
	owner     string
	ttl       time.Duration
	err       error
}

func (s *testRoundStore) SaveCursorRound(_ context.Context, id, value string, ttl time.Duration) error {
	s.id, s.value, s.ttl = id, value, ttl
	return s.err
}

func (s *testRoundStore) LoadCursorRound(_ context.Context, id string) (string, error) {
	if s.id != id {
		return "", s.err
	}
	if s.value == "claimed" {
		return "", ErrRoundClaimed
	}
	return s.value, s.err
}

func (s *testRoundStore) ClaimCursorRound(_ context.Context, id, value, owner string) (bool, error) {
	if s.err == nil && s.value == "" && value == "" {
		s.id, s.value, s.owner = id, "claimed", owner
		return true, nil
	}
	if s.err != nil || s.id != id || s.value != value {
		return false, s.err
	}
	s.value, s.owner = "claimed", owner
	return true, nil
}

func (s *testRoundStore) AllowCursorHistoryRetry(_ context.Context, id, original, replacement string) (bool, error) {
	if s.id != id || s.value != "claimed" || original == "" || original != s.owner || s.err != nil {
		return false, s.err
	}
	s.value = replacement
	return true, nil
}

func TestCursorIncludedRestartsWithClientHistory(t *testing.T) {
	for _, responses := range []bool{false, true} {
		t.Run(fmt.Sprintf("responses=%v", responses), func(t *testing.T) {
			const upstream = "original-upstream"
			const tools = `"tools":[{"type":"function","name":"lookup","parameters":{"type":"object"}}]`
			parse := func(items string) cursorcloud.CreateAgentRequest {
				t.Helper()
				field := "messages"
				if responses {
					field = "input"
				}
				body := fmt.Sprintf(`{"model":"grok-4.6","stream":true,%s,"%s":[{"role":"user","content":"private question"}%s]}`, tools, field, items)
				input, err := cursorcloud.ParseInference([]byte(body), responses, "grok-4.6")
				require.NoError(t, err)
				req := input.Agent
				req.CallerAccountID, req.CallerKeyID = 13, 17
				return req
			}
			initial := parse("")
			profile, err := toolProfile(initial)
			require.NoError(t, err)
			store := &testRoundStore{}
			ctx := WithRoundStore(t.Context(), store)
			runCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			run := &toolRun{
				ctx: runCtx, cancel: cancel, events: make(chan turnEvent, 2), profile: profile,
				callerKeyID: initial.CallerKeyID, callerAccountID: initial.CallerAccountID,
				owner: credentialOwner(upstream, initial), credential: cursorCredentialHash(upstream),
			}
			ids := []string{clientCallPrefix + processInstanceTag + "_one", clientCallPrefix + processInstanceTag + "_two"}
			// Older gateways issued multi-call batches. Verify these can
			// still recover after an upgrade even though new turns are serial.
			legacy := &waitingRound{run: run, prefixLen: len(initial.Prompt.Text), prefix: sha256.Sum256([]byte(initial.Prompt.Text))}
			for i, id := range ids {
				legacy.calls = append(legacy.calls, &clientCall{wire: cursorcloud.ToolCall{
					ID: id, Name: "lookup", Arguments: fmt.Sprintf(`{"private-arg":%d}`, i),
				}, reply: make(chan string, 1)})
			}
			require.NoError(t, legacy.register(ctx, initial))
			t.Cleanup(func() {
				issuedCalls.Lock()
				defer issuedCalls.Unlock()
				if b := issuedCalls.byID[ids[0]]; b != nil {
					b.removeLocked()
				}
			})
			require.Equal(t, toolReplyTTL, store.ttl)
			for _, private := range []string{"private question", "private-arg", upstream, ids[0], "lookup"} {
				require.NotContains(t, store.value, private)
			}
			items := fmt.Sprintf(`,{"role":"assistant","tool_calls":[
				{"id":"%s","type":"function","function":{"name":"lookup","arguments":"{\"private-arg\":0}"}},
				{"id":"%s","type":"function","function":{"name":"lookup","arguments":"{\"private-arg\":1}"}}]},
				{"role":"tool","tool_call_id":"%s","content":"结果乙"},
				{"role":"tool","tool_call_id":"%s","content":"结果甲"}`, ids[0], ids[1], ids[1], ids[0])
			if responses {
				items = fmt.Sprintf(`,{"type":"reasoning","summary":[]},
					{"type":"function_call","call_id":"%s","name":"lookup","arguments":"{\"private-arg\":0}"},
					{"type":"function_call","call_id":"%s","name":"lookup","arguments":"{\"private-arg\":1}"},
					{"type":"function_call_output","call_id":"%s","output":"结果乙"},
					{"type":"function_call_output","call_id":"%s","output":"结果甲"}`, ids[0], ids[1], ids[1], ids[0])
			}
			req := parse(items)
			keys := []string{"unrelated", upstream}
			cp, err := LookupCheckpoint(ctx, store, 17, []string{ids[1], ids[0]})
			require.NoError(t, err)
			require.EqualValues(t, 13, cp.AccountID())
			key, err := cp.Key(req, keys)
			require.NoError(t, err)
			require.Equal(t, upstream, key)

			// Lose the entire in-memory callback and change the process tag,
			// leaving just the shared store and OpenAI request available.
			issuedCalls.Lock()
			issuedCalls.byID[ids[0]].removeLocked()
			issuedCalls.Unlock()
			cancel()
			oldTag := processInstanceTag
			processInstanceTag = "replacement"
			defer func() { processInstanceTag = oldTag }()
			for _, bad := range [][]string{ids[:1], {ids[0], ids[0]}, {ids[1], "other"}, {"call_ci_unknown"}} {
				_, err := LookupCheckpoint(ctx, store, 17, bad)
				require.ErrorIs(t, err, ErrInvalidToolOutput)
			}
			_, err = LookupCheckpoint(ctx, store, 18, ids)
			require.ErrorIs(t, err, ErrInvalidToolOutput)
			cp, err = LookupCheckpoint(ctx, store, 17, ids)
			require.NoError(t, err)
			for _, change := range []func(*cursorcloud.CreateAgentRequest){
				func(q *cursorcloud.CreateAgentRequest) { q.CallerAccountID++ },
				func(q *cursorcloud.CreateAgentRequest) { q.CallerKeyID++ },
				func(q *cursorcloud.CreateAgentRequest) { q.Model.ID = "grok-4.7" },
				func(q *cursorcloud.CreateAgentRequest) { q.Tools = nil },
				func(q *cursorcloud.CreateAgentRequest) { q.Prompt.Text = "changed" },
				func(q *cursorcloud.CreateAgentRequest) { q.Prompt.Images = []cursorcloud.Image{{Data: "new"}} },
				func(q *cursorcloud.CreateAgentRequest) { q.ToolOutputCalls = nil },
				func(q *cursorcloud.CreateAgentRequest) { q.ToolOutputCalls[0].Arguments = "{}" },
			} {
				bad := parse(items)
				change(&bad)
				_, err := cp.Key(bad, keys)
				require.ErrorIs(t, err, ErrInvalidToolOutput)
			}
			_, err = cp.Key(req, []string{"unrelated"})
			require.ErrorIs(t, err, ErrInvalidToolOutput)
			key, err = cp.Key(req, keys)
			require.NoError(t, err)
			require.Equal(t, upstream, key)
			recovered, err := cp.claim(ctx, &req, nil)
			require.NoError(t, err)
			require.True(t, recovered)
			require.Empty(t, req.ToolOutputs)
			_, err = cp.claim(ctx, &req, nil)
			require.ErrorIs(t, err, ErrInvalidToolOutput)
			_, err = LookupCheckpoint(ctx, store, 17, ids)
			require.ErrorIs(t, err, ErrInvalidToolOutput)

			var sends atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/sdk.v1.SdkAgentService/CreateAgent":
					_, _ = io.WriteString(w, `{"agentId":"recovered"}`)
				case "/sdk.v1.SdkAgentService/Send":
					sends.Add(1)
					var body struct{ Message struct{ Text string } }
					n, _, err := readConnectFrames(r.Body, func(frame []byte) error {
						return json.Unmarshal(frame, &body)
					})
					if err != nil || n != 1 {
						t.Errorf("expected one Connect request frame, got %d: %v", n, err)
						return
					}
					for _, part := range []string{"private question", "结果甲", "结果乙", "tool_call lookup id=" + ids[1]} {
						if strings.Count(body.Message.Text, part) != 1 {
							t.Errorf("expected one %q in recovered transcript", part)
						}
					}
					writeFrame(w, 0, []byte(`{"sdkMessage":{"type":"assistant","message":{"content":[{"type":"text","text":"finished"}]}}}`))
					writeFrame(w, 0, []byte(`{"result":{"runId":"resumed","status":"FINISHED","result":{"result":"finished","usage":{"inputTokens":10,"cacheReadTokens":0,"cacheWriteTokens":0,"outputTokens":2,"totalTokens":12}}}}`))
					writeFrame(w, 2, []byte(`{}`))
				case "/sdk.v1.SdkAgentService/CloseAgent":
					_, _ = io.WriteString(w, `{}`)
				default:
					t.Errorf("unexpected SDK request: %s", r.URL.Path)
				}
			}))
			defer srv.Close()
			var stream strings.Builder
			final, usage, err := runAt(ctx, bridgeEndpoint{url: srv.URL, http: srv.Client()}, key, req, nil, func(d Delta) error {
				stream.WriteString(d.Text)
				return nil
			})
			require.NoError(t, err)
			require.EqualValues(t, 1, sends.Load())
			require.Equal(t, "finished", stream.String())
			require.Equal(t, "FINISHED", final.Status)
			require.NotNil(t, usage)
			require.Equal(t, 12, usage.TotalTokens)
		})
	}
}

func TestCursorIncludedCheckpointStoreFailure(t *testing.T) {
	store := &testRoundStore{err: errors.New("private backend error")}
	ctx := WithRoundStore(t.Context(), store)
	r := &toolRun{callerKeyID: 1, callerAccountID: 2}
	b := &waitingRound{run: r, prefixLen: 4, prefix: sha256.Sum256([]byte("test")), calls: []*clientCall{{
		wire: cursorcloud.ToolCall{ID: "call_ci_123", Name: "lookup", Arguments: "{}"},
	}}}
	require.ErrorIs(t, b.saveCheckpoint(ctx, cursorcloud.CreateAgentRequest{}), ErrRoundStore)
	_, err := LookupCheckpoint(ctx, store, 1, []string{"call_ci_123"})
	require.ErrorIs(t, err, ErrRoundStore)
	require.NotContains(t, err.Error(), "private")
	other, err := LookupCheckpoint(ctx, store, 1, []string{"provider_call"})
	require.NoError(t, err)
	require.Nil(t, other)
}

func TestCursorIncludedCheckpointLiveCallbackIsUsedOnce(t *testing.T) {
	req := cursorcloud.CreateAgentRequest{
		CallerKeyID: 71, CallerAccountID: 51,
		Prompt: cursorcloud.Prompt{Text: "USER:\noriginal"},
		Model:  &cursorcloud.ModelSelection{ID: "grok-4.6"},
	}
	store := &testRoundStore{}
	ctx := WithRoundStore(t.Context(), store)
	profile, err := toolProfile(req)
	require.NoError(t, err)
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	run := &toolRun{
		ctx: runCtx, cancel: cancel, events: make(chan turnEvent, 1), profile: profile,
		callerKeyID: 71, callerAccountID: 51, owner: credentialOwner("original", req), credential: cursorCredentialHash("original"),
	}
	id := clientCallPrefix + processInstanceTag + "_live"
	call := &clientCall{wire: cursorcloud.ToolCall{ID: id, Name: "lookup", Arguments: "{}"}, reply: make(chan string, 1)}
	run.events <- turnEvent{call: call}
	_, _, err = run.next(ctx, req, nil, nil)
	require.NoError(t, err)
	req.Prompt.Text += "\n\nTOOL id=" + id + ":\nanswer"
	req.ToolOutputs = map[string]string{id: "answer"}
	cp, err := LookupCheckpoint(ctx, store, 71, []string{id})
	require.NoError(t, err)
	key, err := cp.Key(req, []string{"other", "original"})
	require.NoError(t, err)
	require.Equal(t, "original", key)
	recovered, err := cp.claim(ctx, &req, nil)
	require.NoError(t, err)
	require.False(t, recovered)
	same, err := resumeToolRound(run.owner, profile, req)
	require.NoError(t, err)
	require.Same(t, run, same)
	require.Len(t, call.reply, 1)
	require.Equal(t, "answer", <-call.reply)
	_, err = LookupCheckpoint(ctx, store, 71, []string{id})
	require.ErrorIs(t, err, ErrInvalidToolOutput)
}

func TestCursorIncludedCheckpointNativeAndCustomHistory(t *testing.T) {
	req, err := cursorcloud.ParseInference([]byte(`{
		"model":"grok-4.6",
		"tools":[{"type":"custom","name":"format_doc"},{"type":"apply_patch"}],
		"input":[
			{"role":"user","content":"update"},
			{"type":"custom_tool_call","name":"format_doc","call_id":"call_ci_fmt","input":"中文"},
			{"type":"apply_patch_call","call_id":"call_ci_patch","operation":{"path":"doc.md","type":"delete_file"}},
			{"type":"apply_patch_call_output","call_id":"call_ci_patch","output":"ok"},
			{"type":"custom_tool_call_output","call_id":"call_ci_fmt","output":"formatted"}
		]}`), true, "grok-4.6")
	require.NoError(t, err)
	expected := []cursorcloud.ToolCall{
		visibleCall(req.Agent, cursorcloud.ToolCall{ID: "call_ci_fmt", Name: "format_doc", Arguments: `{"input":"中文"}`}),
		visibleCall(req.Agent, cursorcloud.ToolCall{ID: "call_ci_patch", Name: "apply_patch", Arguments: `{"operation_type":"delete_file","path":"doc.md"}`}),
	}
	require.Equal(t, callDigest(expected), callDigest(req.Agent.ToolOutputCalls))
	req.Agent.ToolOutputCalls[0].Arguments = `{"type":"delete_file","path":"another.md"}`
	require.NotEqual(t, callDigest(expected), callDigest(req.Agent.ToolOutputCalls))
}
