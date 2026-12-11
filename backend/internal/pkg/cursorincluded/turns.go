package cursorincluded

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
)

// The SDK has one live Send with host callbacks. OpenAI clients have one HTTP
// request per tool round. Suspend the actual callback until its output arrives;
// a synthetic success and a fresh Send cannot convey a real execution result.
const (
	clientCallPrefix = "call_ci_"
	toolReplyTTL     = 2 * time.Minute
)

var (
	toolRunSlots         = make(chan struct{}, 128)
	ErrInvalidToolOutput = errors.New("invalid included tool output")
	issuedCalls          = struct {
		sync.Mutex
		byID map[string]*waitingRound
	}{byID: make(map[string]*waitingRound)}
)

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
	ctx       context.Context // independent of the HTTP request between tool rounds
	cancel    context.CancelFunc
	events    chan turnEvent
	owner     [32]byte
	profile   [32]byte
	allowed   map[string]bool // immutable
	metered   cursorcloud.Usage
	stepUsage *cursorcloud.Usage
	usageMu   sync.Mutex
}

type waitingRound struct {
	run       *toolRun
	calls     []*clientCall
	timer     *time.Timer
	prefixLen int
	prefix    [32]byte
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
	c := &clientCall{wire: cursorcloud.ToolCall{ID: clientCallPrefix + rand.Text(), Name: name, Arguments: args}, reply: make(chan string, 1)}
	if err := r.publish(turnEvent{call: c}); err != nil {
		return "", err
	}
	select {
	case output := <-c.reply:
		return output, nil
	case <-ctx.Done():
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
}

func (r *toolRun) takeStepUsage() *cursorcloud.Usage {
	r.usageMu.Lock()
	defer r.usageMu.Unlock()
	u := r.stepUsage
	r.stepUsage = nil
	return u
}

func runAt(ctx context.Context, ep bridgeEndpoint, apiKey string, req cursorcloud.CreateAgentRequest, pulse func() error, onDelta func(Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
	ownerRaw, _ := json.Marshal([]any{sha256.Sum256([]byte(strings.TrimSpace(apiKey))), req.CallerKeyID, req.CallerAccountID})
	owner := sha256.Sum256(ownerRaw)
	config, err := json.Marshal([]any{req.Model, customToolDefs(req.Tools), req.ToolChoice, req.DisableLocalTools, req.ToolKinds, req.CustomNames, req.NamespaceTools})
	if err != nil {
		return cursorcloud.Run{}, nil, err
	}
	profile := sha256.Sum256(config)
	if r, err := resumeToolRound(owner, profile, req); err != nil {
		return cursorcloud.Run{}, nil, err
	} else if r != nil {
		return r.next(ctx, req, pulse, onDelta)
	}
	if len(req.Tools) == 0 || req.DisableLocalTools || req.ToolChoice == "none" {
		return runOnce(ctx, ep, apiKey, req, pulse, onDelta, nil)
	}
	select {
	case toolRunSlots <- struct{}{}:
	default:
		return cursorcloud.Run{}, nil, errors.New("included tool session capacity reached")
	}
	runCtx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	r := &toolRun{ctx: runCtx, cancel: cancel, owner: owner, profile: profile, events: make(chan turnEvent, 32), allowed: make(map[string]bool, len(req.Tools))}
	for _, tool := range req.Tools {
		r.allowed[tool.Name] = true
	}
	go func() {
		defer func() { <-toolRunSlots }()
		run, usage, err := runOnce(runCtx, ep, apiKey, req, nil, func(d Delta) error { return r.publish(turnEvent{delta: d}) }, r)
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
	var batch *waitingRound
	for id := range req.ToolOutputs {
		if !strings.HasPrefix(id, clientCallPrefix) {
			continue // history from a different provider/session
		}
		b := issuedCalls.byID[id]
		if b == nil || b.run.owner != owner || (batch != nil && b != batch) {
			return nil, fmt.Errorf("%w: no matching pending call for this client (expired or already used)", ErrInvalidToolOutput)
		}
		batch = b
	}
	if batch == nil {
		return nil, nil
	}
	if len(batch.calls) != len(req.ToolOutputs) {
		return nil, fmt.Errorf("%w: expected one tool output for each pending call", ErrInvalidToolOutput)
	}
	for _, c := range batch.calls {
		if _, ok := req.ToolOutputs[c.wire.ID]; !ok {
			return nil, fmt.Errorf("%w: call_id mismatch", ErrInvalidToolOutput)
		}
	}
	batch.removeLocked()
	// Never resume with stale permissions, instructions or an edited history.
	text := req.Prompt.Text
	if batch.run.profile != profile || len(text) <= batch.prefixLen || sha256.Sum256([]byte(text[:batch.prefixLen])) != batch.prefix || !strings.HasPrefix(text[batch.prefixLen:], "\n\n") {
		batch.run.cancel()
		return nil, fmt.Errorf("%w: tool session does not match this request", ErrInvalidToolOutput)
	}
	for _, c := range batch.calls {
		c.reply <- req.ToolOutputs[c.wire.ID]
	}
	return batch.run, nil
}

func (r *toolRun) next(ctx context.Context, req cursorcloud.CreateAgentRequest, pulse func() error, onDelta func(Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
	var text, reasoning strings.Builder
	var calls []*clientCall
	var batchTimer *time.Timer
	var ready <-chan time.Time
	var tick <-chan time.Time
	if pulse != nil {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		tick = t.C
	}
	handedOff := false
	defer func() {
		if batchTimer != nil {
			batchTimer.Stop()
		}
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
			return cursorcloud.Run{Status: "CANCELLED", Result: &empty}, u, ctx.Err()
		case <-r.ctx.Done():
			return cursorcloud.Run{}, nil, r.ctx.Err()
		case <-tick:
			if err := pulse(); err != nil {
				return cursorcloud.Run{}, nil, err
			}
		case e := <-r.events:
			switch {
			case e.end != nil:
				run := e.end.run
				s := text.String()
				run.Result = &s
				run.Reasoning = reasoning.String()
				if e.end.err == nil && (req.ToolChoice == "required" || strings.HasPrefix(req.ToolChoice, "call:")) {
					return run, remainingUsage(e.end.usage, r.metered), errors.New("included model returned no tool call for required tool_choice")
				}
				return run, remainingUsage(e.end.usage, r.metered), e.end.err
			case e.call != nil:
				calls = append(calls, e.call)
				if batchTimer == nil {
					batchTimer = time.NewTimer(150 * time.Millisecond)
					ready = batchTimer.C
				}
			default:
				text.WriteString(e.delta.Text)
				reasoning.WriteString(e.delta.Thinking)
				if onDelta != nil {
					if err := onDelta(e.delta); err != nil {
						return cursorcloud.Run{}, nil, err
					}
				}
			}
		case <-ready:
			b := &waitingRound{run: r, calls: calls, prefixLen: len(req.Prompt.Text), prefix: sha256.Sum256([]byte(req.Prompt.Text))}
			issuedCalls.Lock()
			b.timer = time.AfterFunc(toolReplyTTL, func() {
				issuedCalls.Lock()
				defer issuedCalls.Unlock()
				if issuedCalls.byID[b.calls[0].wire.ID] == b {
					b.removeLocked()
					r.cancel()
				}
			})
			s := text.String()
			run := cursorcloud.Run{ID: calls[0].wire.ID, Status: "FINISHED", Result: &s, Reasoning: reasoning.String()}
			for _, c := range calls {
				issuedCalls.byID[c.wire.ID] = b
				run.ToolCalls = append(run.ToolCalls, c.wire)
			}
			u := r.takeStepUsage()
			addUsage(&r.metered, u)
			handedOff = true
			issuedCalls.Unlock()
			return run, u, nil
		}
	}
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
