package cursorincluded

import (
	"context"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/tidwall/gjson"
)

func TestResumeToolRoundContinuesTheWaitingClientRun(t *testing.T) {
	originalMap := issuedCalls.byID
	issuedCalls.byID = make(map[string]*waitingRound)
	t.Cleanup(func() { issuedCalls.Lock(); issuedCalls.byID = originalMap; issuedCalls.Unlock() })

	runCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	owner := sha256.Sum256([]byte("client/account"))
	profile := sha256.Sum256([]byte("allowed tools and model"))
	prefix := "USER:\nEdit the file."
	r := &toolRun{
		ctx: runCtx, cancel: cancel, owner: owner, profile: profile,
		events:  make(chan turnEvent, 8),
		allowed: map[string]bool{"read_file": true, "write_file": true},
	}
	calls := []*clientCall{
		{wire: cursorcloud.ToolCall{ID: "call_ci_read", Name: "read_file", Arguments: `{"path":"README.md"}`}, reply: make(chan string, 1)},
		{wire: cursorcloud.ToolCall{ID: "call_ci_write", Name: "write_file", Arguments: `{"path":"README.md","contents":"updated"}`}, reply: make(chan string, 1)},
	}
	b := &waitingRound{run: r, calls: calls, prefixLen: len(prefix), prefix: sha256.Sum256([]byte(prefix))}
	b.timer = time.AfterFunc(time.Minute, func() {})
	issuedCalls.Lock()
	for _, c := range calls {
		issuedCalls.byID[c.wire.ID] = b
	}
	issuedCalls.Unlock()

	req := cursorcloud.CreateAgentRequest{
		Prompt: cursorcloud.Prompt{Text: prefix + "\n\nTOOL id=call_ci_read\ncontents\n\nTOOL id=call_ci_write\nsaved"},
		ToolOutputs: map[string]string{
			"call_ci_read":  "the file contents",
			"call_ci_write": "saved README.md",
		},
	}
	got, err := resumeToolRound(owner, profile, req)
	if err != nil || got != r {
		t.Fatalf("resumed run=%p, want %p, err=%v", got, r, err)
	}
	for i, want := range []string{"the file contents", "saved README.md"} {
		select {
		case actual := <-calls[i].reply:
			if actual != want {
				t.Fatalf("call %s result=%q, want %q", calls[i].wire.ID, actual, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("call %s was not resumed", calls[i].wire.ID)
		}
	}
	issuedCalls.Lock()
	left := len(issuedCalls.byID)
	issuedCalls.Unlock()
	if left != 0 {
		t.Fatalf("resumed calls still registered: %d", left)
	}
}

func TestResumeToolRoundRejectsWrongOwnerAndDoesNotConsumeCall(t *testing.T) {
	originalMap := issuedCalls.byID
	issuedCalls.byID = make(map[string]*waitingRound)
	t.Cleanup(func() { issuedCalls.Lock(); issuedCalls.byID = originalMap; issuedCalls.Unlock() })
	r := &toolRun{ctx: context.Background(), owner: sha256.Sum256([]byte("owner A")), profile: sha256.Sum256([]byte("profile"))}
	c := &clientCall{wire: cursorcloud.ToolCall{ID: "call_ci_owned", Name: "read_file"}, reply: make(chan string, 1)}
	b := &waitingRound{run: r, calls: []*clientCall{c}}
	b.timer = time.AfterFunc(time.Minute, func() {})
	issuedCalls.Lock()
	issuedCalls.byID[c.wire.ID] = b
	issuedCalls.Unlock()

	_, err := resumeToolRound(sha256.Sum256([]byte("owner B")), r.profile, cursorcloud.CreateAgentRequest{
		ToolOutputs: map[string]string{c.wire.ID: "result"},
	})
	if err == nil || !errors.Is(err, ErrInvalidToolOutput) || !strings.Contains(err.Error(), "no matching pending call") {
		t.Fatalf("cross-owner tool reply error=%v", err)
	}
	issuedCalls.Lock()
	_, stillPending := issuedCalls.byID[c.wire.ID]
	issuedCalls.Unlock()
	if !stillPending {
		t.Fatal("rejected output consumed another client's pending call")
	}
}

func TestResumeToolRoundDoesNotReuseStaleToolPermissions(t *testing.T) {
	originalMap := issuedCalls.byID
	issuedCalls.byID = make(map[string]*waitingRound)
	t.Cleanup(func() { issuedCalls.Lock(); issuedCalls.byID = originalMap; issuedCalls.Unlock() })
	ctx, cancel := context.WithCancel(context.Background())
	r := &toolRun{ctx: ctx, cancel: cancel, owner: sha256.Sum256([]byte("owner")), profile: sha256.Sum256([]byte("before edit"))}
	c := &clientCall{wire: cursorcloud.ToolCall{ID: "call_ci_stale", Name: "write_file"}, reply: make(chan string, 1)}
	b := &waitingRound{run: r, calls: []*clientCall{c}, prefixLen: len("USER:\nold"), prefix: sha256.Sum256([]byte("USER:\nold"))}
	b.timer = time.AfterFunc(time.Minute, func() {})
	issuedCalls.Lock()
	issuedCalls.byID[c.wire.ID] = b
	issuedCalls.Unlock()

	got, err := resumeToolRound(r.owner, sha256.Sum256([]byte("different profile")), cursorcloud.CreateAgentRequest{
		Prompt:      cursorcloud.Prompt{Text: "USER:\nold\n\nTOOL id=call_ci_stale\nsaved"},
		ToolOutputs: map[string]string{c.wire.ID: "saved"},
	})
	if got != nil || !errors.Is(err, ErrInvalidToolOutput) {
		t.Fatalf("stale continuation run=%p err=%v", got, err)
	}
	select {
	case <-r.ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("stale tool session was not cancelled")
	}
	select {
	case <-c.reply:
		t.Fatal("stale tool output reached an agent with different permissions")
	default:
	}
}

func TestResumeToolRoundAcceptsOnlyTheCompleteCallBatch(t *testing.T) {
	originalMap := issuedCalls.byID
	issuedCalls.byID = make(map[string]*waitingRound)
	t.Cleanup(func() { issuedCalls.Lock(); issuedCalls.byID = originalMap; issuedCalls.Unlock() })
	owner, profile := sha256.Sum256([]byte("owner")), sha256.Sum256([]byte("profile"))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r := &toolRun{ctx: ctx, cancel: cancel, owner: owner, profile: profile}
	calls := []*clientCall{
		{wire: cursorcloud.ToolCall{ID: "call_ci_1", Name: "read_file"}, reply: make(chan string, 1)},
		{wire: cursorcloud.ToolCall{ID: "call_ci_2", Name: "write_file"}, reply: make(chan string, 1)},
	}
	b := &waitingRound{run: r, calls: calls}
	b.timer = time.AfterFunc(time.Minute, func() {})
	issuedCalls.Lock()
	for _, c := range calls {
		issuedCalls.byID[c.wire.ID] = b
	}
	issuedCalls.Unlock()

	_, err := resumeToolRound(owner, profile, cursorcloud.CreateAgentRequest{
		ToolOutputs: map[string]string{"call_ci_1": "only the first result arrived"},
	})
	if err == nil || !errors.Is(err, ErrInvalidToolOutput) || !strings.Contains(err.Error(), "each pending call") {
		t.Fatalf("partial tool batch error=%v", err)
	}
	issuedCalls.Lock()
	pending := len(issuedCalls.byID)
	issuedCalls.Unlock()
	if pending != 2 {
		t.Fatalf("partial tool batch consumed pending calls: %d", pending)
	}
	// Deliberately stop this synthetic run so its test timer and registration
	// do not survive the test.
	cancel()
	issuedCalls.Lock()
	b.removeLocked()
	issuedCalls.Unlock()
}

func TestModelCallUsageNormalizesIncludedCounters(t *testing.T) {
	u := modelCallUsage(gjson.Parse(`{"inputTokens":4830,"outputTokens":32,"cacheReadTokens":2560,"cacheWriteTokens":0,"reasoningTokens":31}`))
	if u == nil {
		t.Fatal("valid completed model-call counters were discarded")
	}
	if u.InputTokens != 2270 || u.OutputTokens != 32 || u.CacheReadTokens != 2560 || u.TotalTokens != 4862 {
		t.Fatalf("normalized model-call usage = %+v", u)
	}
	if got := remainingUsage(&cursorcloud.Usage{InputTokens: 2270, OutputTokens: 32, CacheReadTokens: 2560, TotalTokens: 4862}, *u); got == nil || got.TotalTokens != 0 {
		t.Fatalf("a fully billed run returned invalid final usage: %+v", got)
	}
}
