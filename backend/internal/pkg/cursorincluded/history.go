package cursorincluded

import (
	"context"
	"net/http"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
)

// HistoryOutcome contains neither provider text nor caller or agent IDs.
type HistoryOutcome struct {
	Attempts       int    `json:"history_attempts,omitempty"`
	FirstFrames    int    `json:"history_first_frames,omitempty"`
	FirstUsage     bool   `json:"history_first_usage,omitempty"`
	RetryDecision  string `json:"history_retry,omitempty"`
	RetryAvailable bool   `json:"history_retry_available,omitempty"`
	PublishFailed  bool   `json:"history_publish_failed,omitempty"`
}

func terminalHistoryError(err error) (cursorcloud.IncludedFailure, bool) {
	f, ok := cursorcloud.IncludedFailureOf(err)
	return f, ok && !f.ReadFailed && f.RetryBlocked == "" && f.Stage == cursorcloud.IncludedStageTerminal &&
		f.Source == "sdk_result" && f.Category == "sdk_internal" && !f.MessageHint &&
		(f.SDKStatus == "ERROR" || f.SDKStatus == "FAILED")
}

// Only a clean, explicitly failed SDK turn may offer a new client-initiated
// text-only attempt. Never turn an ambiguous transport error or a provider
// policy response into permission to submit another inference.
func retryableTerminalStatus(f cursorcloud.IncludedFailure) bool {
	return !f.ReadFailed && f.RetryBlocked == "" && f.Stage == cursorcloud.IncludedStageTerminal &&
		f.Source == "sdk_status" && f.Category == "unclassified" && f.ProviderCode == "" &&
		!f.MessageHint && (f.SDKStatus == "ERROR" || f.SDKStatus == "FAILED")
}

// BareInferenceFailure applies only to fresh inference. An unknown result
// alone is never retryable. A matching GetRun may independently identify a
// transient failure by code (not free-form text). Live callbacks and history
// retain their own narrower policies.
func BareInferenceFailure(err error) (cursorcloud.IncludedFailure, bool) {
	f, ok := cursorcloud.IncludedFailureOf(err)
	transient := f.Source == "sdk_snapshot" && f.Stage == cursorcloud.IncludedStageTerminal &&
		(f.SDKStatus == "ERROR" || f.SDKStatus == "FAILED") && !f.MessageHint &&
		!f.ReadFailed && f.RetryBlocked == "" && f.ProviderCode != "" && f.ProviderCode != "unrecognized" &&
		(f.Category == "unavailable" || f.Category == "overloaded" || f.Category == "sdk_internal")
	return f, ok && f.HTTPStatus == http.StatusOK && f.Frames > 0 && (retryableTerminalStatus(f) || transient)
}

// Only a tool-free answer can be generated again. Both Sends share the
// original request deadline, one SSE writer and one admission receipt.
func (a checkpointAdmission) runHistory(ctx context.Context, ep bridgeEndpoint, key string, original, prompt cursorcloud.CreateAgentRequest, pulse func() error, onDelta func(Delta) error) (cursorcloud.Run, *cursorcloud.Usage, error) {
	h := HistoryOutcome{Attempts: 1}
	if a.observer != nil {
		defer func() { a.observer.History = h }()
	}
	run, usage, err := runOnce(ctx, ep, key, prompt, pulse, onDelta, nil)
	f, internal := terminalHistoryError(err)
	if ctx.Err() != nil || (!internal && !retryableTerminalStatus(f)) {
		return run, usage, err
	}
	h.FirstFrames, h.FirstUsage = f.Frames, usage != nil
	deadline, bounded := ctx.Deadline()
	switch {
	case a.cp.record.HistoryFinal:
		h.RetryDecision = "final_attempt"
		return run, usage, err
	case !internal:
		// An unspecified failed status is not evidence of a transient
		// internal error. Never automatically retry it on this stream.
		h.RetryDecision = "client_retry_only"
	case onDelta != nil && run.Result != nil && *run.Result != "":
		h.RetryDecision = "text_already_sent"
	case bounded && time.Until(deadline) < 5*time.Second:
		h.RetryDecision = "deadline_near"
	case a.observer == nil || a.observer.AdmitRetry == nil || !a.observer.AdmitRetry(ctx):
		h.RetryDecision = "not_admitted"
	default:
		if ctx.Err() != nil {
			return run, usage, err
		}
		h.Attempts, h.RetryDecision = 2, "automatic"
		deliver := onDelta
		if onDelta != nil && run.Reasoning != "" {
			// Never splice a different run's thinking into an open SSE item.
			deliver = func(d Delta) error {
				if d.Text == "" {
					return nil
				}
				return onDelta(Delta{Text: d.Text})
			}
		}
		next, nextUsage, nextErr := runOnce(ctx, ep, key, prompt, pulse, deliver, nil)
		if nextUsage != nil {
			addUsage(nextUsage, usage)
			usage = nextUsage
		} else if usage != nil {
			// Do not attribute the first run's usage to an unmetered run.
			next.ID = run.ID
		}
		run, err = next, nextErr
		if _, internal := terminalHistoryError(err); !internal || ctx.Err() != nil {
			return run, usage, err
		}
	}
	// A failed CAS leaves the batch closed and the original error intact.
	if ctx.Err() == nil {
		h.PublishFailed = a.cp.publishFinalHistory(ctx, original, key) != nil
		h.RetryAvailable = !h.PublishFailed
	}
	return run, usage, err
}
