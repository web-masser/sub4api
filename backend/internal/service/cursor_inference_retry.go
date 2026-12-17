package service

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
)

type cursorInferenceSend func(context.Context, func(cursorincluded.Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error)

// Only a fresh Responses stream is eligible. The caller excludes every
// checkpoint, tool continuation and replay. Both attempts share the same
// request, deadline, account, model and SSE state.
func (o *cursorOutput) freshInference(ctx context.Context, progress *cursorProgress, slot int,
	send cursorInferenceSend, deliver func(cursorincluded.Delta) error, rotate func(context.Context, bool) error,
) (cursorcloud.Run, *cursorcloud.Usage, error) {
	first, failed := cursorincluded.WithFailureSignal(ctx)
	prefix := cursorInferencePrefix{ctx: first, failed: failed, deliver: deliver}
	r, u, err := prefix.run(send)
	if f, ok := cursorincluded.BareInferenceFailure(err); ok {
		progress.InferenceAttempts = 1
		progress.InferenceSlot, progress.InferenceFrames = slot, f.Frames
		switch {
		case o.writeFailed || prefix.committed:
			progress.InferenceRetry = "output_started"
		case u != nil:
			progress.InferenceRetry = "usage_reported"
		case len(r.ToolCalls) != 0 || (r.Status != "ERROR" && r.Status != "FAILED"):
			progress.InferenceRetry = "unsafe_run"
		case !cursorInferenceTimeLeft(ctx):
			progress.InferenceRetry = "deadline_near"
		default:
			admitCtx, stop := context.WithTimeout(ctx, 2*time.Second)
			admitErr := rotate(admitCtx, false)
			stop()
			if admitErr == nil && cursorInferenceTimeLeft(ctx) {
				progress.InferenceAttempts, progress.InferenceRetry = 2, "automatic"
				return send(ctx, deliver)
			}
			progress.InferenceRetry = "not_admitted"
		}
	}
	if !prefix.committed && ctx.Err() == nil && !o.writeFailed {
		prefix.flush()
	}
	if err == nil {
		err = prefix.err
	}
	if err == nil {
		err = ctx.Err()
	}
	return r, u, err
}

// Delay only the first few deltas of a fresh Responses stream, not the
// response.created event, keepalives, tool continuations or the retry.
// Once any delta is committed, even reasoning, switching runs is unsafe.
type cursorInferencePrefix struct {
	ctx       context.Context
	failed    *atomic.Bool
	mu        sync.Mutex
	timer     *time.Timer
	deliver   func(cursorincluded.Delta) error
	pending   []cursorincluded.Delta
	bytes     int
	textChars int
	committed bool
	err       error
}

func (p *cursorInferencePrefix) run(send cursorInferenceSend) (cursorcloud.Run, *cursorcloud.Usage, error) {
	defer p.stop()
	return send(p.ctx, p.accept)
}

func (p *cursorInferencePrefix) accept(d cursorincluded.Delta) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil || (d.Text == "" && d.Thinking == "") {
		return p.err
	}
	if !p.committed {
		p.bytes += len(d.Thinking) + len(d.Text)
		p.textChars += utf8.RuneCountInString(d.Text)
		if p.bytes < 8192 && p.textChars < 96 && len(p.pending) < 256 {
			p.pending = append(p.pending, d)
			if p.timer == nil {
				p.timer = time.AfterFunc(2*time.Second, func() {
					p.mu.Lock()
					defer p.mu.Unlock()
					if p.timer != nil && p.ctx.Err() == nil && !p.failed.Load() {
						p.flush()
					}
				})
			}
			return nil
		}
		p.flush()
	}
	if p.err == nil {
		p.err = p.deliver(d)
	}
	return p.err
}

// Called under mu while streaming, or by the handler alone after stop.
func (p *cursorInferencePrefix) flush() error {
	p.committed = true
	for _, d := range p.pending {
		if p.err = p.deliver(d); p.err != nil {
			break
		}
	}
	p.pending = nil
	return p.err
}

// Wait out any in-progress timer write. A queued callback must not touch
// the converter or the gin writer after the handler takes ownership back.
func (p *cursorInferencePrefix) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.timer != nil {
		p.timer.Stop()
		p.timer = nil
	}
}

func cursorInferenceTimeLeft(ctx context.Context) bool {
	deadline, bounded := ctx.Deadline()
	return ctx.Err() == nil && (!bounded || time.Until(deadline) >= 5*time.Second)
}
