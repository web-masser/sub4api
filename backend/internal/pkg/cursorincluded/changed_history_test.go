package cursorincluded

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"strings"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/stretchr/testify/require"
)

func TestCursorIncludedChangedHistory(t *testing.T) {
	const (
		tools  = `"tools":[{"type":"function","name":"lookup"}],`
		user   = `{"role":"user","content":"question"}`
		call   = `{"type":"function_call","call_id":"CALL_ID","name":"lookup","arguments":"{}"},`
		result = `{"type":"function_call_output","call_id":"CALL_ID","output":"real-result-37"}`
	)
	id := clientCallPrefix + processInstanceTag + "_lookup"
	keys := []string{"other", "original"}
	parse := func(t *testing.T, responses bool, options, history string) cursorcloud.CreateAgentRequest {
		t.Helper()
		field := "messages"
		if responses {
			field = "input"
		}
		body := `{"model":"grok-4.6","stream":true,` + options + `"` + field + `":[` + strings.ReplaceAll(history, "CALL_ID", id) + `]}`
		in, err := cursorcloud.ParseInference([]byte(body), responses, "")
		require.NoError(t, err)
		in.Agent.CallerKeyID, in.Agent.CallerAccountID = 71, 51
		return in.Agent
	}
	pending := func(t *testing.T, responses bool, store *testRoundStore) (*Checkpoint, *toolRun, *clientCall) {
		t.Helper()
		initial := parse(t, responses, tools+`"instructions":"time 09:00",`, user)
		profile, err := toolProfile(initial)
		require.NoError(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		r := &toolRun{
			ctx: ctx, cancel: cancel, events: make(chan turnEvent, 1), profile: profile,
			callerKeyID: 71, callerAccountID: 51, owner: credentialOwner("original", initial), credential: cursorCredentialHash("original"),
		}
		t.Cleanup(func() {
			cancel()
			issuedCalls.Lock()
			defer issuedCalls.Unlock()
			if b := issuedCalls.byID[id]; b != nil && b.run == r {
				b.removeLocked()
			}
		})
		c := &clientCall{wire: cursorcloud.ToolCall{ID: id, Name: "lookup", Arguments: "{}"}, reply: make(chan string, 1)}
		r.events <- turnEvent{call: c}
		var rounds RoundStore
		if store != nil {
			rounds = store
		}
		_, _, err = r.next(WithRoundStore(ctx, rounds), initial, nil, nil)
		require.NoError(t, err)
		cp, err := LookupCheckpoint(ctx, rounds, 71, []string{id})
		require.NoError(t, err)
		return cp, r, c
	}

	t.Run("rotated_key_claim_guards", func(t *testing.T) {
		store := &testRoundStore{}
		cp, r, c := pending(t, true, store)
		ids := []string{id}
		_, err := LookupCheckpointForCaller(t.Context(), store, 72, 55, ids)
		require.ErrorIs(t, err, ErrGatewayKeyChanged, "legacy records have no authenticated user binding")
		record := cp.record
		record.CallerUserID = 55
		save := func() {
			raw, err := json.Marshal(record)
			require.NoError(t, err)
			store.value = string(raw)
		}
		record.RetryDigest = "already accepted"
		save()
		_, err = LookupCheckpointForCaller(t.Context(), store, 72, 55, ids)
		require.ErrorIs(t, err, ErrGatewayKeyChanged)
		record.RetryDigest = ""
		save()
		other, err := LookupCheckpointForCaller(t.Context(), store, 72, 55, ids)
		require.NoError(t, err)
		require.Zero(t, other.AccountID())
		require.True(t, other.HistoryOnly())
		req := parse(t, true, tools+`"instructions":"time 09:00",`, user+","+call+result)
		req.CallerUserID, req.CallerKeyID, req.CallerAccountID = 55, 72, 52
		prepared, key, err := other.PrepareForward(req, keys)
		require.NoError(t, err)
		require.Empty(t, key)
		_, err = other.Key(req, keys)
		require.ErrorIs(t, err, ErrInvalidToolOutput)
		for _, change := range []func(*cursorcloud.CreateAgentRequest){
			func(q *cursorcloud.CreateAgentRequest) { q.Responses = false },
			func(q *cursorcloud.CreateAgentRequest) { q.CallerUserID++ },
			func(q *cursorcloud.CreateAgentRequest) { q.CallerKeyID++ },
			func(q *cursorcloud.CreateAgentRequest) { q.ToolChoice = "required" },
			func(q *cursorcloud.CreateAgentRequest) { q.ToolOutputCalls = nil },
			func(q *cursorcloud.CreateAgentRequest) { q.Prompt.Images = []cursorcloud.Image{{Data: testImagePNG}} },
			func(q *cursorcloud.CreateAgentRequest) { q.Model = &cursorcloud.ModelSelection{ID: "grok-4.7"} },
		} {
			bad := req
			change(&bad)
			_, err := prepared.claim(t.Context(), &bad, nil)
			require.ErrorIs(t, err, ErrInvalidToolOutput)
			require.Equal(t, other.value, store.value)
		}
		store.value = ""
		_, err = prepared.claim(t.Context(), &req, nil)
		require.ErrorIs(t, err, ErrRoundClaimed, "expired cross-key authority cannot be recreated")
		require.Empty(t, store.value)
		require.NoError(t, r.ctx.Err())
		require.Empty(t, c.reply)
	})

	for _, protocol := range []string{"responses", "chat"} {
		responses := protocol == "responses"
		history := user + "," + call + result
		if !responses {
			history = user + `,{"role":"assistant","tool_calls":[{"id":"CALL_ID","type":"function","function":{"name":"lookup","arguments":"{}"}}]},
				{"role":"tool","tool_call_id":"CALL_ID","content":"real-result-37"}`
		}
		for _, tc := range []struct{ name, options string }{
			{"instructions", tools + `"instructions":"time 09:01",`},
			{"changed_tools", `"tools":[{"type":"function","name":"lookup","description":"new description"}],"instructions":"time 09:00",`},
			{"omitted_tools", `"instructions":"time 09:00",`},
			{"disabled_tools", tools + `"tool_choice":"none","instructions":"time 09:00",`},
		} {
			t.Run(protocol+"/"+tc.name, func(t *testing.T) {
				store := &testRoundStore{}
				cp, r, c := pending(t, responses, store)
				req := parse(t, responses, tc.options, history)
				_, err := cp.Key(req, keys)
				require.ErrorIs(t, err, ErrInvalidToolOutput)
				prepared, key, err := cp.Prepare(req, keys)
				require.NoError(t, err)
				require.Equal(t, "original", key)
				require.EqualValues(t, 51, prepared.AccountID())
				require.True(t, prepared.HistoryOnly())
				require.False(t, prepared.Detached())
				require.NoError(t, r.ctx.Err())

				before := len(toolRunSlots)
				var sends int
				var streamed string
				ep := historyBridge(t, &sends)
				ctx := WithCheckpoint(t.Context(), prepared, nil)
				run, _, err := runAt(ctx, ep, key, req, nil, func(d Delta) error {
					streamed += d.Text
					return nil
				})
				require.NoError(t, err)
				require.Equal(t, "continued", streamed)
				require.Empty(t, run.ToolCalls)
				require.ErrorIs(t, r.ctx.Err(), context.Canceled)
				require.Empty(t, c.reply)
				issuedCalls.Lock()
				left := issuedCalls.byID[id]
				issuedCalls.Unlock()
				require.Nil(t, left)
				_, _, err = runAt(ctx, ep, key, req, nil, nil)
				require.ErrorIs(t, err, ErrRoundClaimed)
				require.Equal(t, 1, sends)
				require.Len(t, toolRunSlots, before)
			})
		}
	}

	t.Run("equivalent_settings_keep_callback", func(t *testing.T) {
		store := &testRoundStore{}
		cp, r, c := pending(t, true, store)
		const options = `"instructions":"time 09:00","tool_choice":"auto","tools":[{"type":"function","name":"lookup","parameters":{"properties":{},"type":"object"}}],`
		req := parse(t, true, options, `{"content":"question"},`+call+result)
		bad := parse(t, true, options, user+","+strings.Replace(call, "lookup", "other", 1)+result)
		_, _, err := cp.Prepare(bad, keys)
		require.ErrorIs(t, err, ErrInvalidToolOutput)
		prepared, key, err := cp.Prepare(req, keys)
		require.NoError(t, err)
		require.False(t, prepared.HistoryOnly())
		require.Same(t, cp, prepared)
		r.events <- turnEvent{end: &turnResult{run: cursorcloud.Run{Status: "FINISHED"}}}
		var sends int
		_, _, err = runAt(WithCheckpoint(t.Context(), prepared, nil), historyBridge(t, &sends), key, req, nil, nil)
		require.NoError(t, err)
		require.Zero(t, sends)
		require.Len(t, c.reply, 1)
		require.Equal(t, "real-result-37", <-c.reply)
	})

	t.Run("equivalent_call_echoes", func(t *testing.T) {
		store := &testRoundStore{}
		cp, r, c := pending(t, true, store)
		const options = tools + `"instructions":"time 09:00",`
		for _, echo := range []string{
			call + call, // output_item.done and response.completed
			strings.Replace(call, `"{}"`, `"\"{}\""`, 1),
			strings.Replace(call, `"lookup"`, `"functions.lookup"`, 1),
			strings.Replace(call, `"call_id"`, `"tool_call_id"`, 1),
		} {
			req := parse(t, true, options, user+","+echo+result)
			prepared, key, err := cp.Prepare(req, keys)
			require.NoError(t, err, echo)
			require.Equal(t, "original", key)
			require.False(t, prepared.HistoryOnly())
		}
		for _, echo := range []string{
			call + strings.Replace(call, "lookup", "another", 1),
			call + strings.Replace(call, "CALL_ID", "call_ci_other", 1),
			call + strings.Replace(call, `"{}"`, `{"x":1}`, 1),
			strings.Replace(call, `"{}"`, `{"x":null}`, 1),
		} {
			_, _, err := cp.Prepare(parse(t, true, options, user+","+echo+result), keys)
			require.ErrorIs(t, err, ErrInvalidToolOutput, echo)
		}
		require.NoError(t, r.ctx.Err())
		require.Equal(t, cp.value, store.value)
		req := parse(t, true, options, user+","+call+call+result)
		prepared, key, err := cp.Prepare(req, keys)
		require.NoError(t, err)
		r.events <- turnEvent{end: &turnResult{run: cursorcloud.Run{Status: "FINISHED"}, usage: &cursorcloud.Usage{InputTokens: 5, OutputTokens: 1, TotalTokens: 6}}}
		_, usage, err := runAt(WithCheckpoint(t.Context(), prepared, nil), bridgeEndpoint{}, key, req, nil, nil)
		require.NoError(t, err)
		require.Equal(t, 6, usage.TotalTokens)
		require.Len(t, c.reply, 1)
		require.Equal(t, "real-result-37", <-c.reply)
		_, err = LookupCheckpoint(t.Context(), store, 71, []string{id})
		require.ErrorIs(t, err, ErrRoundClaimed)
	})

	t.Run("isolated_argument_guards", func(t *testing.T) {
		store := &testRoundStore{}
		cp, r, c := pending(t, true, store)
		const options = tools + `"instructions":"time 09:00",`
		changed := strings.Replace(call, `"{}"`, `{"x":"private-argument"}`, 1)
		makeRequest := func() cursorcloud.CreateAgentRequest {
			return parse(t, true, options, user+","+changed+result)
		}
		req := makeRequest()
		prepared, key, err := cp.PrepareForward(req, keys)
		require.NoError(t, err)
		require.True(t, prepared.HistoryOnly())
		require.False(t, cp.HistoryOnly())
		require.Equal(t, "arguments", prepared.ContextChange())
		require.Equal(t, "original", key)
		_, err = cp.Key(req, keys)
		require.ErrorIs(t, err, ErrInvalidToolOutput)
		_, _, err = cp.PrepareForward(req, []string{"wrong-key"})
		require.ErrorIs(t, err, ErrInvalidToolOutput)
		for _, change := range []func(*cursorcloud.CreateAgentRequest){
			func(q *cursorcloud.CreateAgentRequest) { q.CallerKeyID++ },
			func(q *cursorcloud.CreateAgentRequest) { q.CallerAccountID++ },
			func(q *cursorcloud.CreateAgentRequest) { q.Model.ID = "grok-4.7" },
			func(q *cursorcloud.CreateAgentRequest) { q.Prompt.Images = []cursorcloud.Image{{Data: "different"}} },
			func(q *cursorcloud.CreateAgentRequest) { q.ToolChoice = "required" },
			func(q *cursorcloud.CreateAgentRequest) { q.ToolChoice = "call:lookup" },
			func(q *cursorcloud.CreateAgentRequest) { q.ToolOutputCalls[0].Name = "wrong" },
			func(q *cursorcloud.CreateAgentRequest) { q.ToolOutputCalls[0].ID = "call_ci_wrong" },
			func(q *cursorcloud.CreateAgentRequest) { q.ToolOutputs["call_ci_other"] = "unrelated" },
			func(q *cursorcloud.CreateAgentRequest) { q.ToolOutputCalls = append(q.ToolOutputCalls, c.wire) },
			func(q *cursorcloud.CreateAgentRequest) { q.HasUserHistory = false },
			func(q *cursorcloud.CreateAgentRequest) { q.Responses = false },
			func(q *cursorcloud.CreateAgentRequest) { q.ToolHistoryEnd = 0 },
		} {
			invalid := makeRequest()
			change(&invalid)
			_, _, err = cp.PrepareForward(invalid, keys)
			require.ErrorIs(t, err, ErrInvalidToolOutput)
			_, err = prepared.claim(t.Context(), &invalid, nil)
			require.ErrorIs(t, err, ErrInvalidToolOutput)
		}
		for _, change := range []func(*cursorcloud.CreateAgentRequest){
			func(q *cursorcloud.CreateAgentRequest) { q.ToolOutputs[id] = "different" },
			func(q *cursorcloud.CreateAgentRequest) { q.ToolOutputCalls[0].Arguments = "{}" },
			func(q *cursorcloud.CreateAgentRequest) { q.ToolHistoryEnd++ },
		} {
			invalid := makeRequest()
			change(&invalid)
			_, err = prepared.claim(t.Context(), &invalid, nil)
			require.ErrorIs(t, err, ErrInvalidToolOutput)
		}
		require.NoError(t, r.ctx.Err())
		require.Empty(t, c.reply)
		require.Equal(t, cp.value, store.value)
		require.NotContains(t, store.value, "private-argument")
		// A verified continuation won the claim during queueing. The loser
		// must neither cancel the live run nor start its own inference.
		won, err := store.ClaimCursorRound(t.Context(), cp.id, cp.value, "winner")
		require.NoError(t, err)
		require.True(t, won)
		var sends int
		_, _, err = runAt(WithCheckpoint(t.Context(), prepared, nil), historyBridge(t, &sends), key, req, nil, nil)
		require.ErrorIs(t, err, ErrRoundClaimed)
		require.Zero(t, sends)
		require.NoError(t, r.ctx.Err())
		require.Empty(t, c.reply)
	})

	t.Run("local_only_and_one_shot", func(t *testing.T) {
		cp, r, c := pending(t, true, nil)
		req := parse(t, true, tools, user+","+call+result)
		prepared, key, err := cp.Prepare(req, keys)
		require.NoError(t, err)
		require.True(t, prepared.HistoryOnly())
		require.Equal(t, "history", prepared.ContextChange())
		ctx := WithCheckpoint(t.Context(), prepared, nil)
		var sends int
		ep := historyBridge(t, &sends)
		_, _, err = runAt(ctx, ep, key, req, nil, nil)
		require.NoError(t, err)
		require.ErrorIs(t, r.ctx.Err(), context.Canceled)
		require.Empty(t, c.reply)
		_, _, err = runAt(ctx, ep, key, req, nil, nil)
		require.ErrorIs(t, err, ErrRoundClaimed)
		require.Equal(t, 1, sends)
	})

	t.Run("duplicate_echo_history_retry", func(t *testing.T) {
		store := &testRoundStore{}
		cp, _, _ := pending(t, true, store)
		req := parse(t, true, tools, user+","+call+call+result)
		prepared, key, err := cp.Prepare(req, keys)
		require.NoError(t, err)
		require.True(t, prepared.HistoryOnly())
		copy := req
		recovered, err := prepared.claim(t.Context(), &copy, nil)
		require.NoError(t, err)
		require.True(t, recovered)
		require.NoError(t, prepared.publishFinalHistory(t.Context(), req, key))
		final, err := LookupCheckpoint(t.Context(), store, 71, []string{id})
		require.NoError(t, err)
		_, _, err = final.Prepare(req, keys)
		require.NoError(t, err)
		req.ToolOutputs[id] = "edited"
		_, _, err = final.Prepare(req, keys)
		require.ErrorIs(t, err, ErrInvalidToolOutput)
	})

	t.Run("legacy_requires_exact_match", func(t *testing.T) {
		store := &testRoundStore{}
		cp, _, _ := pending(t, true, store)
		const options = tools + `"instructions":"time 09:00",`
		req := parse(t, true, options, user+","+call+result)
		record := cp.record
		record.Issuer = "previous"
		record.LastUser, record.Model = [32]byte{}, [32]byte{}
		var err error
		record.Profile, err = legacyToolProfile(req)
		require.NoError(t, err)
		raw, err := json.Marshal(record)
		require.NoError(t, err)
		store.value = string(raw)
		legacy, err := LookupCheckpoint(t.Context(), store, 71, []string{id})
		require.NoError(t, err)
		prepared, key, err := legacy.Prepare(req, keys)
		require.NoError(t, err)
		require.Equal(t, "original", key)
		require.False(t, prepared.HistoryOnly())
		_, _, err = legacy.Prepare(parse(t, true, tools, user+","+call+result), keys)
		require.ErrorIs(t, err, ErrInvalidToolOutput)
	})

	t.Run("reject_unverified_history", func(t *testing.T) {
		store := &testRoundStore{}
		cp, r, c := pending(t, true, store)
		const updated = tools + `"instructions":"time 09:01",`
		const history = user + "," + call + result
		for _, tc := range []struct{ name, history string }{
			{"question", strings.Replace(history, "question", "another task", 1)},
			{"arguments", strings.Replace(history, `"{}"`, `"{\"x\":1}"`, 1)},
			{"missing_user", call + result},
			{"missing_call", user + "," + result},
		} {
			_, _, err := cp.Prepare(parse(t, true, updated, tc.history), keys)
			require.ErrorIs(t, err, ErrInvalidToolOutput, tc.name)
		}
		for _, modify := range []func(*cursorcloud.CreateAgentRequest){
			func(q *cursorcloud.CreateAgentRequest) { q.ToolChoice = "required" },
			func(q *cursorcloud.CreateAgentRequest) { q.ToolChoice = "call:lookup" },
			func(q *cursorcloud.CreateAgentRequest) { q.Model.ID = "grok-4.7" },
			func(q *cursorcloud.CreateAgentRequest) { q.Prompt.Images = []cursorcloud.Image{{Data: testImagePNG}} },
			func(q *cursorcloud.CreateAgentRequest) { q.CallerAccountID++ },
			func(q *cursorcloud.CreateAgentRequest) { q.CallerKeyID++ },
		} {
			req := parse(t, true, updated, history)
			modify(&req)
			_, _, err := cp.Prepare(req, keys)
			require.ErrorIs(t, err, ErrInvalidToolOutput)
		}
		req := parse(t, true, updated, history)
		_, _, err := cp.Prepare(req, []string{"other"})
		require.ErrorIs(t, err, ErrInvalidToolOutput)
		require.NoError(t, r.ctx.Err())
		require.Equal(t, cp.value, store.value)

		// Losing a race after read-only preparation must leave the winning callback intact.
		prepared, key, err := cp.Prepare(req, keys)
		require.NoError(t, err)
		ok, err := store.ClaimCursorRound(t.Context(), cp.id, cp.value, "winner")
		require.NoError(t, err)
		require.True(t, ok)
		var sends int
		_, _, err = runAt(WithCheckpoint(t.Context(), prepared, nil), historyBridge(t, &sends), key, req, nil, nil)
		require.ErrorIs(t, err, ErrRoundClaimed)
		require.Zero(t, sends)
		require.NoError(t, r.ctx.Err())
		require.Empty(t, c.reply)
		key, err = ContinuationKey(req, keys)
		require.NoError(t, err)
		require.Equal(t, "original", key)
	})
}

func TestCursorIncludedVisibleCallMatchesResponsesEcho(t *testing.T) {
	const body = `{"model":"grok-4.6","tools":[{"type":"shell"},{"type":"custom","name":"format_doc"}],"input":[
		{"role":"user","content":"question"},
		{"type":"shell_call","call_id":"call_ci_s","action":{"commands":["echo hi"],"timeout_ms":null,"max_output_length":null}},
		{"type":"custom_tool_call","call_id":"call_ci_fmt","name":"format_doc","input":"{\"text\":\"hello\"}"},
		{"type":"shell_call_output","call_id":"call_ci_s","output":"hi"},
		{"type":"custom_tool_call_output","call_id":"call_ci_fmt","output":"formatted"}
	]}`
	in, err := cursorcloud.ParseInference([]byte(body), true, "")
	require.NoError(t, err)
	want := []cursorcloud.ToolCall{
		visibleCall(in.Agent, cursorcloud.ToolCall{ID: "call_ci_s", Name: "shell", Arguments: `{"commands":["echo hi"]}`}),
		visibleCall(in.Agent, cursorcloud.ToolCall{ID: "call_ci_fmt", Name: "format_doc", Arguments: `{"text":"hello"}`}),
	}
	require.Equal(t, callDigest(want), callDigest(in.Agent.ToolOutputCalls))
	want[0].Arguments = `{"commands":["echo changed"]}`
	require.NotEqual(t, callDigest(want), callDigest(in.Agent.ToolOutputCalls))
}

func TestCursorIncludedArgumentEquivalence(t *testing.T) {
	const schema = `{"type":"object","properties":{"path":{"type":"string","default":"doc"},"limit":{"type":"integer","default":10},"flags":{"type":"boolean"},"nullable":{"type":["string","null"]}},"required":["path"]}`
	const id = "call_ci_test_schema"
	base := historyRequest(t, true)
	base.Tools[0].Parameters = json.RawMessage(schema)
	base.ToolOutputs = map[string]string{id: "ok"}
	original := cursorcloud.ToolCall{ID: id, Name: "lookup", Arguments: `{"path":"doc","n":[9007199254740993,1.00,1e-2],"flags":null}`}
	b := waitingRound{run: &toolRun{profile: profileDigest(t, base)}, calls: []*clientCall{{wire: original}}}
	require.NoError(t, b.saveCheckpoint(t.Context(), base))
	const simple = `{"path":"doc","n":[9007199254740993,1,0.01]}`
	for _, tc := range []struct{ args, mismatch string }{
		{original.Arguments, ""},
		{simple, ""},
		{strings.Replace(simple, "{", `{"limit":10.0,`, 1), ""},
		{strings.Replace(simple, "{", `{"flags":false,`, 1), "arguments"},
		{strings.Replace(simple, "{", `{"limit":9,`, 1), "arguments"},
		{strings.Replace(simple, "{", `{"limit":"10",`, 1), "arguments"},
		{strings.Replace(simple, "{", `{"nullable":null,`, 1), "arguments"},
		{strings.Replace(simple, "{", `{"unknown":null,`, 1), "arguments"},
		{strings.Replace(simple, `"path":"doc",`, "", 1), "arguments"},
		{strings.Replace(simple, "doc", "changed", 1), "arguments"},
		{strings.Replace(simple, "0993", "0992", 1), "arguments"},
		{strings.Replace(simple, "0.01", "1e2000000000", 1), "arguments"},
	} {
		base.ToolOutputCalls = []cursorcloud.ToolCall{{ID: id, Name: "lookup", Arguments: tc.args}}
		require.Equal(t, tc.mismatch, b.record.callEchoMismatch(base), tc.args)
	}
	base.ToolOutputCalls[0].Arguments = strings.Replace(simple, "{", `{"limit":9,`, 1)
	base.Tools[0].Parameters = json.RawMessage(strings.Replace(schema, "10", "9", 1))
	require.Equal(t, "arguments", b.record.callEchoMismatch(base), "a changed schema cannot authorize a changed argument")
}

func TestCursorIncludedNamespaceEcho(t *testing.T) {
	original := cursorcloud.ToolCall{ID: "call_ci_one", Name: "editor__lookup", Arguments: `{"path":"doc","flags":null}`}
	record := roundRecord{Calls: callDigest([]cursorcloud.ToolCall{original}), CallName: sha256.Sum256([]byte(original.Name))}
	const base = `{"model":"grok-4.6","tools":[{"type":"namespace","name":"editor","tools":[{"type":"function","name":"lookup"}]}],"input":[
		{"role":"user","content":"question"},
		{"type":"function_call","call_id":"call_ci_one","name":"lookup","arguments":{"flags":null,"path":"doc"}},
		{"type":"function_call_output","call_id":"call_ci_one","output":"result"}]}`
	for _, tc := range []struct{ change, with, mismatch string }{
		{"", "", ""},
		{`"name":"lookup","arguments"`, `"name":"editor.lookup","arguments"`, ""},
		{`"name":"lookup","arguments"`, `"name":"editor__lookup","arguments"`, ""},
		{`"name":"lookup","arguments"`, `"namespace":"editor","name":"lookup","arguments"`, ""},
		{`"flags":null,`, "", "arguments"},
		{`"doc"`, `"edited"`, "arguments"},
		{`"call_ci_one"`, `"call_ci_different"`, "id"},
		{`"name":"lookup","arguments"`, `"name":"other","arguments"`, "name"},
		{`],"input"`, `,{"type":"namespace","name":"another","tools":[{"type":"function","name":"lookup"}]}],"input"`, "name"},
		{`],"input"`, `,{"type":"function","name":"lookup"}],"input"`, "name"},
	} {
		body := strings.Replace(base, tc.change, tc.with, 1)
		in, err := cursorcloud.ParseInference([]byte(body), true, "")
		require.NoError(t, err)
		require.Equal(t, tc.mismatch, record.callEchoMismatch(in.Agent), tc.with)
	}
}
