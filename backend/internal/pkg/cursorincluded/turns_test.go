package cursorincluded

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync"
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
	scope := cursorcloud.CreateAgentRequest{CallerAccountID: 8, CallerKeyID: 9}
	owner := credentialOwner("original-upstream", scope)
	profile := sha256.Sum256([]byte("allowed tools and model"))
	prefix := "USER:\nEdit the file."
	r := &toolRun{
		ctx: runCtx, cancel: cancel, owner: owner, credential: cursorCredentialHash("original-upstream"),
		callerKeyID: scope.CallerKeyID, callerAccountID: scope.CallerAccountID, profile: profile,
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
		CallerAccountID: scope.CallerAccountID,
		CallerKeyID:     scope.CallerKeyID,
		Prompt:          cursorcloud.Prompt{Text: prefix + "\n\nTOOL id=call_ci_read\ncontents\n\nTOOL id=call_ci_write\nsaved"},
		ToolOutputs: map[string]string{
			"call_ci_read":  "the file contents",
			"call_ci_write": "saved README.md",
		},
	}
	for _, keys := range [][]string{{"original-upstream", "other"}, {"other", "original-upstream"}} {
		if key, err := ContinuationKey(req, keys); err != nil || key != "original-upstream" {
			t.Fatalf("tool result lost its upstream key: %v", err)
		}
	}
	accountID, found, err := ContinuationAccountID(scope.CallerKeyID, []string{"call_ci_read", "call_ci_write"})
	if err != nil || !found || accountID != scope.CallerAccountID {
		t.Fatalf("continuation account = %d, found=%v, err=%v", accountID, found, err)
	}
	if _, _, err := ContinuationAccountID(scope.CallerKeyID+1, []string{"call_ci_read", "call_ci_write"}); err == nil || !strings.Contains(err.Error(), "different gateway API key") {
		t.Fatalf("foreign API key continuation error = %v", err)
	}
	if _, _, err := ContinuationAccountID(scope.CallerKeyID, []string{"call_ci_read"}); err == nil || !strings.Contains(err.Error(), "each pending call") {
		t.Fatalf("partial continuation batch error = %v", err)
	}
	if _, _, err := ContinuationAccountID(scope.CallerKeyID, []string{"call_ci_read", "provider_call"}); err == nil || !strings.Contains(err.Error(), "mixed") {
		t.Fatalf("mixed-provider continuation error = %v", err)
	}
	otherAccount := req
	otherAccount.CallerAccountID++
	if _, err := ContinuationKey(otherAccount, []string{"original-upstream"}); err == nil || !strings.Contains(err.Error(), "different Cursor account") {
		t.Fatalf("account reroute diagnostic = %v", err)
	}
	otherClientKey := req
	otherClientKey.CallerKeyID++
	if _, err := ContinuationKey(otherClientKey, []string{"original-upstream"}); err == nil || !strings.Contains(err.Error(), "different gateway API key") {
		t.Fatalf("API key diagnostic = %v", err)
	}
	if _, err := ContinuationKey(req, []string{"replaced-upstream"}); err == nil || !strings.Contains(err.Error(), "removed or changed") {
		t.Fatalf("removed upstream key diagnostic = %v", err)
	}
	if _, err := ContinuationKey(req, []string{"other"}); !errors.Is(err, ErrInvalidToolOutput) {
		t.Fatalf("removed upstream key should not resume on a different key: %v", err)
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

func TestMissingToolCallDiagnosticsIdentifyProcessAndReplyWindow(t *testing.T) {
	if reason := missingToolCallReason(clientCallPrefix + "legacy"); strings.Contains(reason, "was issued by a different") {
		t.Fatalf("a legacy or rewritten ID is not evidence of a process switch: %q", reason)
	}
	if toolReplyTTL != 9*time.Minute || toolRunTTL != 10*time.Minute {
		t.Fatalf("reply/run windows = %s/%s, want 9m/10m", toolReplyTTL, toolRunTTL)
	}
	localID := clientCallPrefix + processInstanceTag + "_missing"
	if reason := missingToolCallReason(localID); !strings.Contains(reason, "expired or was already consumed") {
		t.Fatalf("same-process missing call diagnostic = %q", reason)
	}
	foreignID := clientCallPrefix + processInstanceTag + "x_missing"
	if reason := missingToolCallReason(foreignID); !strings.Contains(reason, "different or restarted gateway process") {
		t.Fatalf("foreign-process missing call diagnostic = %q", reason)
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
	if err == nil || !errors.Is(err, ErrInvalidToolOutput) || !strings.Contains(err.Error(), "removed or changed") {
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

func TestConcurrentToolRepliesStayWithTheirOwningRuns(t *testing.T) {
	originalMap := issuedCalls.byID
	issuedCalls.Lock()
	issuedCalls.byID = make(map[string]*waitingRound)
	issuedCalls.Unlock()
	t.Cleanup(func() {
		issuedCalls.Lock()
		for _, batch := range issuedCalls.byID {
			batch.timer.Stop()
			if batch.run.cancel != nil {
				batch.run.cancel()
			}
		}
		issuedCalls.byID = originalMap
		issuedCalls.Unlock()
	})

	const count = 64
	profile := sha256.Sum256([]byte("same model and tool profile"))
	type pending struct {
		owner  [32]byte
		run    *toolRun
		call   *clientCall
		prompt string
		result string
	}
	items := make([]pending, count)
	issuedCalls.Lock()
	for i := range items {
		prompt := fmt.Sprintf("USER:\nRequest %d", i)
		callID := fmt.Sprintf("%s%d", clientCallPrefix, i)
		run := &toolRun{
			owner:   sha256.Sum256([]byte(fmt.Sprintf("caller-%d", i))),
			profile: profile,
		}
		call := &clientCall{
			wire:  cursorcloud.ToolCall{ID: callID, Name: "read_file"},
			reply: make(chan string, 1),
		}
		batch := &waitingRound{
			run:       run,
			calls:     []*clientCall{call},
			prefixLen: len(prompt),
			prefix:    sha256.Sum256([]byte(prompt)),
		}
		batch.timer = time.AfterFunc(time.Minute, func() {})
		issuedCalls.byID[callID] = batch
		items[i] = pending{
			owner:  run.owner,
			run:    run,
			call:   call,
			prompt: prompt,
			result: fmt.Sprintf("private-result-%d", i),
		}
	}
	issuedCalls.Unlock()

	start := make(chan struct{})
	errs := make([]error, count)
	var wg sync.WaitGroup
	for i, item := range items {
		wg.Add(1)
		go func(i int, item pending) {
			defer wg.Done()
			<-start
			resumed, err := resumeToolRound(item.owner, profile, cursorcloud.CreateAgentRequest{
				Prompt: cursorcloud.Prompt{Text: item.prompt + "\n\nTOOL id=" + item.call.wire.ID + "\ncompleted"},
				ToolOutputs: map[string]string{
					item.call.wire.ID: item.result,
				},
			})
			if err != nil {
				errs[i] = err
				return
			}
			if resumed != item.run {
				errs[i] = fmt.Errorf("resumed run %p, want %p", resumed, item.run)
				return
			}
			select {
			case got := <-item.call.reply:
				if got != item.result {
					errs[i] = fmt.Errorf("received another caller's result %q, want %q", got, item.result)
				}
			case <-time.After(time.Second):
				errs[i] = errors.New("tool reply was not delivered")
			}
		}(i, item)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("caller %d: %v", i, err)
		}
	}
	issuedCalls.Lock()
	remaining := len(issuedCalls.byID)
	issuedCalls.Unlock()
	if remaining != 0 {
		t.Fatalf("%d completed calls remained registered", remaining)
	}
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
