package cursorincluded

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
)

// The SDK has one live Send with host callbacks. OpenAI clients have one HTTP
// request per tool round. Suspend the actual callback until its output arrives;
// a synthetic success and a fresh Send cannot convey a real execution result.
const (
	clientCallPrefix = "call_ci_"
	toolRunTTL       = 10 * time.Minute
	toolReplyTTL     = toolRunTTL - time.Minute
	firstStepGrace   = 120 * time.Millisecond
)

var (
	toolRunSlots         = make(chan struct{}, 128)
	ErrInvalidToolOutput = errors.New("invalid included tool output")
	processInstanceTag   = rand.Text()[:8]
	issuedCalls          = struct {
		sync.Mutex
		byID map[string]*waitingRound
	}{byID: make(map[string]*waitingRound)}
)

// InvalidToolOutputError keeps the public error safe while retaining the
// reason an operator needs to distinguish an expired callback from an edited
// conversation or a callback sent to a different gateway session.
//
// Reasons are fixed server-authored strings. Never put tool arguments, model
// output, gateway keys, or upstream credentials in this error.
type InvalidToolOutputError struct {
	Reason string
	// Change is a fixed category for diagnostics, never request content.
	Change    string
	Expected  int
	Received  int
	EchoCount int
	Mismatch  string // fixed label, never client data
}

func (e *InvalidToolOutputError) Error() string {
	if e == nil || e.Reason == "" {
		return ErrInvalidToolOutput.Error()
	}
	return ErrInvalidToolOutput.Error() + ": " + e.Reason
}

func (e *InvalidToolOutputError) Unwrap() error { return ErrInvalidToolOutput }

func invalidToolOutput(reason string) error {
	return &InvalidToolOutputError{Reason: reason}
}

func incompleteToolBatch(expected, received int) error {
	return &InvalidToolOutputError{
		Reason:   fmt.Sprintf("expected one output for each pending call (expected %d, received %d); send all original results together without re-running tools", expected, received),
		Expected: expected, Received: received,
	}
}

// NewInvalidToolOutputError creates a safe, fixed-reason validation error for
// checks that happen before a new Included run starts.
func NewInvalidToolOutputError(reason string) error {
	return invalidToolOutput(reason)
}

func missingToolCallReason(id string) string {
	ownerTag, _, tagged := strings.Cut(strings.TrimPrefix(id, clientCallPrefix), "_")
	if !tagged {
		return "no pending callback matches this legacy or rewritten tool call ID; send the original call ID and conversation history"
	}
	if ownerTag == processInstanceTag {
		return "the pending tool callback expired or was already consumed on this gateway process; the reply window is 9 minutes and each tool-result batch can only be used once"
	}
	return "this tool call was issued by a different or restarted gateway process; route the continuation to the original live instance (a load balancer may have selected another replica)"
}

type clientCall struct {
	wire  cursorcloud.ToolCall
	reply chan string
}

type turnResult struct {
	run   cursorcloud.Run
	usage *cursorcloud.Usage
	err   error
}

type turnEvent struct {
	delta Delta
	call  *clientCall
	end   *turnResult
}

type toolRun struct {
	ctx             context.Context // independent of the HTTP request between tool rounds
	cancel          context.CancelFunc
	events          chan turnEvent
	ended           atomic.Bool // SDK Send exited while a tool batch was outstanding
	owner           [32]byte
	credential      [32]byte
	callerKeyID     int64
	callerAccountID int64
	profile         [32]byte
	allowed         map[string]bool // immutable
	metered         cursorcloud.Usage
	stepUsage       *cursorcloud.Usage
	usageMu         sync.Mutex
	firstStep       chan struct{} // closed by the first confirmed model-call usage
	answeredChoice  string        // Chat choice already fulfilled by a validated live tool call
}

type waitingRound struct {
	run       *toolRun
	choice    string
	calls     []*clientCall
	timer     *time.Timer
	prefixLen int
	prefix    [32]byte
	record    roundRecord
}

func (b *waitingRound) removeLocked() {
	for _, c := range b.calls {
		delete(issuedCalls.byID, c.wire.ID)
	}
	b.timer.Stop()
}

func (r *toolRun) publish(e turnEvent) error {
	select {
	case <-r.ctx.Done():
		return r.ctx.Err()
	case r.events <- e:
		return nil
	}
}

func (r *toolRun) invoke(ctx context.Context, name, args string) (string, error) {
	if !r.allowed[name] {
		return "", errors.New("tool was not declared by the caller")
	}
	c := &clientCall{wire: cursorcloud.ToolCall{ID: clientCallPrefix + processInstanceTag + "_" + rand.Text(), Name: name, Arguments: args}, reply: make(chan string, 1)}
	if err := r.publish(turnEvent{call: c}); err != nil {
		return "", err
	}
	select {
	case output := <-c.reply:
		return output, nil
	case <-ctx.Done():
		// This callback can no longer accept an output. Stop the orphaned
		// Send; an unclaimed checkpoint can still recover the full batch.
		r.cancel()
		return "", ctx.Err()
	case <-r.ctx.Done():
		return "", r.ctx.Err()
	}
}

func (r *toolRun) addStepUsage(u *cursorcloud.Usage) {
	if u == nil {
		return
	}
	r.usageMu.Lock()
	defer r.usageMu.Unlock()
	if r.stepUsage == nil {
		r.stepUsage = &cursorcloud.Usage{}
	}
	addUsage(r.stepUsage, u)
	if r.firstStep != nil {
		close(r.firstStep)
		r.firstStep = nil
	}
}

// MCP callbacks and SDK stream frames arrive on different connections.
// Give the first step a short chance to arrive before releasing the HTTP
// request that paid for it. Never drain another call or wait on a resume.
func (r *toolRun) waitFirstStep(ctx context.Context) error {
	r.usageMu.Lock()
	ready := r.firstStep
	r.usageMu.Unlock()
	if ready == nil {
		return nil
	}
	timer := time.NewTimer(firstStepGrace)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-r.ctx.Done():
		return r.ctx.Err()
	case <-ready:
	case <-timer.C:
	}
	return nil
}

func (r *toolRun) takeStepUsage() *cursorcloud.Usage {
	r.usageMu.Lock()
	defer r.usageMu.Unlock()
	u := r.stepUsage
	r.stepUsage = nil
	return u
}

func credentialOwner(apiKey string, req cursorcloud.CreateAgentRequest) [32]byte {
	ownerRaw, _ := json.Marshal([]any{cursorCredentialHash(apiKey), req.CallerKeyID, req.CallerAccountID})
	return sha256.Sum256(ownerRaw)
}

func cursorCredentialHash(apiKey string) [32]byte {
	return sha256.Sum256([]byte(strings.TrimSpace(apiKey)))
}

// ContinuationKey routes a tool result to the same upstream credential as the
// pending call. Never fall back to another key or relax the caller/profile checks.
func ContinuationKey(req cursorcloud.CreateAgentRequest, keys []string) (string, error) {
	batch, err := localRound(req)
	if err != nil || batch == nil {
		return "", err
	}
	return matchingCredential(keys, batch.run.credential)
}

func localRound(req cursorcloud.CreateAgentRequest) (*waitingRound, error) {
	issuedCalls.Lock()
	defer issuedCalls.Unlock()
	ids := make([]string, 0, len(req.ToolOutputs))
	for id := range req.ToolOutputs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	batch, err := pendingRoundLocked(req.CallerKeyID, ids)
	if err != nil || batch == nil {
		return nil, err
	}
	if req.CallerAccountID != batch.run.callerAccountID {
		return nil, invalidToolOutput("tool result was routed to a different Cursor account; keep tool continuations pinned to the original account")
	}
	return batch, nil
}

func matchingCredential(keys []string, credential [32]byte) (string, error) {
	for _, key := range keys {
		if cursorCredentialHash(key) == credential {
			return key, nil
		}
	}
	return "", invalidToolOutput("the Cursor key used for the pending tool call was removed or changed")
}

// ContinuationAccountID finds the original account for a complete live
// Included-tool result batch. It is used before account scheduling so the
// normal account scheduler can reserve capacity and enforce account eligibility
// on the owner instead of randomly selecting a different Cursor account.
func ContinuationAccountID(callerKeyID int64, outputIDs []string) (int64, bool, error) {
	issuedCalls.Lock()
	defer issuedCalls.Unlock()
	batch, err := pendingRoundLocked(callerKeyID, outputIDs)
	if err != nil || batch == nil {
		return 0, false, err
	}
	return batch.run.callerAccountID, true, nil
}

// pendingRoundLocked validates IDs while issuedCalls is held. Non-Included
// provider call IDs are ignored for ordinary requests, but may not be mixed
// with a live Included batch.
func pendingRoundLocked(callerKeyID int64, outputIDs []string) (*waitingRound, error) {
	var batch *waitingRound
	hasOtherID := false
	for _, id := range outputIDs {
		if !strings.HasPrefix(id, clientCallPrefix) {
			hasOtherID = true
			continue
		}
		pending := issuedCalls.byID[id]
		if pending == nil {
			return nil, invalidToolOutput(missingToolCallReason(id))
		}
		switch {
		case pending.run.callerKeyID != callerKeyID:
			return nil, ErrGatewayKeyChanged
		case batch != nil && batch != pending:
			return nil, invalidToolOutput("tool outputs span more than one pending Included tool round")
		}
		batch = pending
	}
	if batch == nil {
		return nil, nil
	}
	if hasOtherID {
		return nil, invalidToolOutput("Included tool outputs cannot be mixed with outputs from another provider call")
	}
	supplied := make(map[string]struct{}, len(outputIDs))
	for _, id := range outputIDs {
		if _, duplicate := supplied[id]; duplicate {
			return nil, invalidToolOutput("duplicate tool output for the same pending call")
		}
		supplied[id] = struct{}{}
	}
	if len(batch.calls) != len(outputIDs) {
		return nil, incompleteToolBatch(len(batch.calls), len(outputIDs))
	}
	for _, call := range batch.calls {
		if _, ok := supplied[call.wire.ID]; !ok {
			return nil, invalidToolOutput("tool call IDs do not match the pending calls; send every tool result from the same tool-call batch together")
		}
	}
	return batch, nil
}

func runAt(ctx context.Context, ep bridgeEndpoint, apiKey string, req cursorcloud.CreateAgentRequest, pulse func() error, onDelta func(Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
	owner := credentialOwner(apiKey, req)
	profile, err := toolProfile(req)
	if err != nil {
		return cursorcloud.Run{}, nil, err
	}
	reserved := false
	reserve := func() error {
		if reserved {
			return nil
		}
		select {
		case toolRunSlots <- struct{}{}:
			reserved = true
			return nil
		default:
			return errors.New("included tool session capacity reached")
		}
	}
	admission, hasCheckpoint := ctx.Value(checkpointKey{}).(checkpointAdmission)
	if hasCheckpoint {
		// Keep the winning receipt local to this execution, even if the same
		// read-only checkpoint is used by two contenders.
		cp := *admission.cp
		admission.cp = &cp
		original := req
		recovered, err := cp.claim(ctx, &req, reserve)
		if err != nil {
			if reserved {
				<-toolRunSlots
			}
			return cursorcloud.Run{}, nil, err
		}
		if admission.observer != nil && admission.observer.Accepted != nil {
			admission.observer.Accepted(recovered)
		}
		// An unverified report permits just this one tool-free answer,
		// never an automatic second Send or a new history-retry ticket.
		if cp.isolated != "" || cp.newKeyID != 0 {
			return runOnce(ctx, ep, apiKey, req, pulse, onDelta, nil)
		}
		if cp.HistoryOnly() && cp.store != nil {
			return admission.runHistory(ctx, ep, apiKey, original, req, pulse, onDelta)
		}
	}
	if r, err := resumeToolRound(owner, profile, req); err != nil {
		return cursorcloud.Run{}, nil, err
	} else if r != nil {
		// Remember downstream write failures separately from provider errors.
		// A disconnected client may repeat this POST after we consumed the
		// callback. Only a verified, tool-free final continuation is safe.
		writeFailed := false
		if hasCheckpoint && pulse != nil {
			heartbeat := pulse
			pulse = func() error {
				err := heartbeat()
				writeFailed = err != nil
				return err
			}
		}
		if hasCheckpoint && onDelta != nil {
			deliver := onDelta
			onDelta = func(d Delta) error {
				err := deliver(d)
				writeFailed = err != nil
				return err
			}
		}
		run, usage, err := r.next(ctx, req, pulse, onDelta)
		f, internal := terminalHistoryError(err)
		// A clean terminal SDK error after delivery used to leave only a
		// tombstone. Do not classify an interrupted read, a provider denial
		// or an unrecognized provider code as a recoverable terminal status.
		terminal := internal || retryableTerminalStatus(f)
		if hasCheckpoint && admission.cp.store != nil && err != nil && len(run.ToolCalls) == 0 &&
			(terminal || writeFailed || (errors.Is(err, context.Canceled) && errors.Is(ctx.Err(), context.Canceled))) &&
			req.HasUserHistory && len(req.ToolOutputCalls) > 0 && !requiresTool(req.ToolChoice) {
			// r.next has stopped this SDK turn. Only the winning owner can
			// replace its receipt. No retry is made on the canceled request.
			if retryErr := admission.cp.publishFinalHistory(ctx, req, apiKey); retryErr != nil {
				slog.WarnContext(ctx, "Cursor Included failed continuation unavailable", "batch_ref", admission.cp.id[:16])
			} else {
				if admission.observer != nil {
					admission.observer.History.RetryAvailable = true
				}
				slog.InfoContext(ctx, "Cursor Included history continuation available after interrupted turn", "batch_ref", admission.cp.id[:16], "terminal", terminal)
			}
		} else if hasCheckpoint && errors.Is(err, context.DeadlineExceeded) && !errors.Is(ctx.Err(), context.Canceled) {
			if retryErr := admission.cp.allowHistoryRetry(ctx, req); retryErr != nil {
				slog.WarnContext(ctx, "Cursor Included could not enable history continuation", "batch_ref", admission.cp.id[:16], "error", retryErr)
			} else {
				slog.InfoContext(ctx, "Cursor Included history continuation available after timeout", "batch_ref", admission.cp.id[:16])
			}
		}
		return run, usage, err
	}
	if len(req.Tools) == 0 || req.DisableLocalTools || req.ToolChoice == "none" {
		if reserved {
			<-toolRunSlots
		}
		return runOnce(ctx, ep, apiKey, req, pulse, onDelta, nil)
	}
	if err := reserve(); err != nil {
		return cursorcloud.Run{}, nil, err
	}
	// The SDK Send spans multiple HTTP requests. Its lifetime is bounded by
	// next's per-turn deadline while active and the batch timer while paused.
	// An absolute deadline here would cut off a newly resumed turn mid-token.
	runCtx, cancel := context.WithCancel(context.Background())
	if signal, ok := ctx.Value(failureSignalKey{}).(*atomic.Bool); ok {
		runCtx = context.WithValue(runCtx, failureSignalKey{}, signal)
	}
	r := &toolRun{
		ctx: runCtx, cancel: cancel, owner: owner, credential: cursorCredentialHash(apiKey),
		callerKeyID: req.CallerKeyID, callerAccountID: req.CallerAccountID,
		profile: profile, events: make(chan turnEvent, 32), allowed: make(map[string]bool, len(req.Tools)),
		firstStep: make(chan struct{}),
	}
	for _, tool := range req.Tools {
		r.allowed[tool.Name] = true
	}
	go func() {
		defer func() { <-toolRunSlots }()
		run, usage, err := runOnce(runCtx, ep, apiKey, req, nil, func(d Delta) error { return r.publish(turnEvent{delta: d}) }, r)
		r.ended.Store(true)
		_ = r.publish(turnEvent{end: &turnResult{run: run, usage: usage, err: err}})
	}()
	return r.next(ctx, req, pulse, onDelta)
}

func resumeToolRound(owner, profile [32]byte, req cursorcloud.CreateAgentRequest) (*toolRun, error) {
	if len(req.ToolOutputs) == 0 {
		return nil, nil
	}
	issuedCalls.Lock()
	defer issuedCalls.Unlock()
	ids := make([]string, 0, len(req.ToolOutputs))
	for id := range req.ToolOutputs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	batch, err := pendingRoundLocked(req.CallerKeyID, ids)
	if err != nil {
		return nil, err
	}
	if batch == nil {
		return nil, nil
	}
	switch {
	case req.CallerAccountID != batch.run.callerAccountID:
		return nil, invalidToolOutput("tool result was routed to a different Cursor account; keep tool continuations pinned to the original account")
	case batch.run.owner != owner:
		return nil, invalidToolOutput("the Cursor key used for the pending tool call was removed or changed")
	}
	batch.removeLocked()
	// Never resume with stale permissions, instructions or an edited history.
	text := req.Prompt.Text
	if batch.run.profile != profile || !matchesPrefix(text, batch.prefixLen, batch.prefix) {
		batch.run.cancel()
		if batch.run.profile != profile {
			return nil, contextMismatch("profile")
		}
		return nil, contextMismatch("history")
	}
	// Chat proxies often repeat tool_choice on the POST returning the
	// result. Only this actual live hand-off can discharge that requirement.
	batch.run.answeredChoice = ""
	if !req.Responses && batch.choice == req.ToolChoice && len(batch.calls) == 1 &&
		(req.ToolChoice == "required" || req.ToolChoice == "call:"+batch.calls[0].wire.Name) {
		batch.run.answeredChoice = req.ToolChoice
	}
	for _, c := range batch.calls {
		c.reply <- req.ToolOutputs[c.wire.ID]
	}
	return batch.run, nil
}

func (r *toolRun) next(ctx context.Context, req cursorcloud.CreateAgentRequest, pulse func() error, onDelta func(Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
	ctx, stop := context.WithTimeout(ctx, toolRunTTL)
	defer stop()
	var text, reasoning strings.Builder
	var tick <-chan time.Time
	if pulse != nil {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		tick = t.C
	}
	handedOff := false
	defer func() {
		if !handedOff {
			r.cancel()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			r.cancel()
			u := r.takeStepUsage()
			if u != nil {
				addUsage(&r.metered, u)
			}
			empty := ""
			return cursorcloud.Run{Status: "CANCELLED", Result: &empty}, u,
				cursorcloud.WrapIncludedFailure(cursorcloud.IncludedStageToolCallback, "tool_turn_context", ctx.Err())
		case <-r.ctx.Done():
			return cursorcloud.Run{}, r.takeStepUsage(), r.ctx.Err()
		case <-tick:
			if err := pulse(); err != nil {
				return cursorcloud.Run{}, r.takeStepUsage(), err
			}
		case e := <-r.events:
			switch {
			case e.end != nil:
				run := e.end.run
				s := text.String()
				run.Result = &s
				run.Reasoning = reasoning.String()
				usage := remainingUsage(e.end.usage, r.metered)
				if usage == nil {
					// An inconsistent summary cannot be subtracted safely.
					// Only use completed steps not handed off on a prior turn.
					usage = r.takeStepUsage()
				}
				satisfied := !req.Responses && len(req.ToolOutputs) == 1 && r.answeredChoice == req.ToolChoice &&
					run.Status == "FINISHED" && strings.TrimSpace(s) != ""
				if e.end.err == nil && requiresTool(req.ToolChoice) && !satisfied {
					return run, usage, errors.New("included model returned no tool call for required tool_choice")
				}
				return run, usage, e.end.err
			case e.call != nil:
				// parallel_tool_calls permits multiple calls, but does not
				// guarantee the client submits all outputs together. Expose
				// exactly one callback per HTTP turn. Leave the rest queued
				// on this same SDK Send until the matching result arrives.
				if len(req.ToolOutputs) == 0 {
					if err := r.waitFirstStep(ctx); err != nil {
						return cursorcloud.Run{}, r.takeStepUsage(), err
					}
				}
				b := &waitingRound{
					run: r, calls: []*clientCall{e.call},
					prefixLen: len(req.Prompt.Text), prefix: sha256.Sum256([]byte(req.Prompt.Text)),
				}
				if !req.Responses {
					b.choice = req.ToolChoice
				}
				if err := b.register(ctx, req); err != nil {
					return cursorcloud.Run{}, r.takeStepUsage(), err
				}
				handedOff = true
				s := text.String()
				run := cursorcloud.Run{
					ID: e.call.wire.ID, Status: "FINISHED", Result: &s, Reasoning: reasoning.String(),
					ToolCalls: []cursorcloud.ToolCall{e.call.wire},
				}
				u := r.takeStepUsage()
				addUsage(&r.metered, u)
				return run, u, nil
			default:
				text.WriteString(e.delta.Text)
				reasoning.WriteString(e.delta.Thinking)
				if onDelta != nil {
					if err := onDelta(e.delta); err != nil {
						return cursorcloud.Run{}, r.takeStepUsage(), err
					}
				}
			}
		}
	}
}

func requiresTool(choice string) bool {
	return choice == "required" || strings.HasPrefix(choice, "call:")
}

func (b *waitingRound) register(ctx context.Context, req cursorcloud.CreateAgentRequest) error {
	// Publish before returning a call to the client, never under the
	// process-wide callback lock. A failed write cancels this run.
	if err := b.saveCheckpoint(ctx, req); err != nil {
		return err
	}
	issuedCalls.Lock()
	defer issuedCalls.Unlock()
	b.timer = time.AfterFunc(toolReplyTTL, func() {
		issuedCalls.Lock()
		defer issuedCalls.Unlock()
		if issuedCalls.byID[b.calls[0].wire.ID] == b {
			b.removeLocked()
			b.run.cancel()
		}
	})
	for _, c := range b.calls {
		issuedCalls.byID[c.wire.ID] = b
	}
	return nil
}

func addUsage(to, u *cursorcloud.Usage) {
	if u != nil {
		to.InputTokens += u.InputTokens
		to.OutputTokens += u.OutputTokens
		to.CacheReadTokens += u.CacheReadTokens
		to.CacheWriteTokens += u.CacheWriteTokens
		to.TotalTokens += u.TotalTokens
	}
}

// The terminal usage is cumulative; do not bill previously reported steps twice.
func remainingUsage(total *cursorcloud.Usage, sent cursorcloud.Usage) *cursorcloud.Usage {
	if total == nil {
		return nil
	}
	u := *total
	u.InputTokens -= sent.InputTokens
	u.OutputTokens -= sent.OutputTokens
	u.CacheReadTokens -= sent.CacheReadTokens
	u.CacheWriteTokens -= sent.CacheWriteTokens
	u.TotalTokens -= sent.TotalTokens
	if !usageExportedValid(u) {
		return nil
	}
	return &u
}
