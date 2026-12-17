package cursorincluded

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/tidwall/gjson"
)

type failureSignalKey struct{}

// WithFailureSignal distinguishes an active stream from a failed one still
// awaiting GetRun or CloseAgent. A tool worker may outlive the HTTP request;
// it receives only a flag, never the handler or writer.
func WithFailureSignal(ctx context.Context) (context.Context, *atomic.Bool) {
	flag := new(atomic.Bool)
	return context.WithValue(ctx, failureSignalKey{}, flag), flag
}

func canInspectFailedRun(f cursorcloud.IncludedFailure) bool {
	// A partial usage record forbids a new Send, but a read-only lookup
	// of the same run can still supply complete counters. Change only
	// the local copy so an inconclusive lookup cannot authorize a retry.
	if f.RetryBlocked == "incomplete_usage" {
		f.RetryBlocked = ""
	}
	// A redacted result code warrants a read, not permission for a new Send.
	unknownResult := f.Stage == cursorcloud.IncludedStageTerminal && f.Source == "sdk_result" &&
		f.ProviderCode == "unrecognized" && f.Category == "unclassified" && !f.MessageHint &&
		!f.ReadFailed && f.RetryBlocked == "" && (f.SDKStatus == "ERROR" || f.SDKStatus == "FAILED")
	return f.HTTPStatus == http.StatusOK && f.Frames > 0 && (retryableTerminalStatus(f) || unknownResult)
}

func blockResend(err error, reason string) {
	var failure *cursorcloud.IncludedError
	if errors.As(err, &failure) {
		failure.Failure.RetryBlocked = reason
	}
}

// Ask the local agent for this run's final error before it is closed. A
// failure of this read-only RPC is not evidence against the provider key.
// Do not forward the prompt, API key or any free-form SDK diagnostics.
func (ep bridgeEndpoint) inspectFailedRun(ctx context.Context, agentID, runID string, usage *cursorcloud.Usage, original error, frames int) (*cursorcloud.Usage, error) {
	ctx, cancel := context.WithTimeout(ctx, 600*time.Millisecond)
	defer cancel()
	body, err := json.Marshal(map[string]any{
		"runId":   runID,
		"options": map[string]string{"agentId": agentID, "runtime": "RUNTIME_LOCAL"},
	})
	if err != nil {
		return usage, original
	}
	raw, err := ep.postJSON(ctx, "/sdk.v1.SdkAgentService/GetRun", body)
	if err != nil || !gjson.ValidBytes(raw) {
		return usage, original
	}
	run := gjson.GetBytes(raw, "run")
	if run.Get("runId").String() != runID || run.Get("agentId").String() != agentID {
		// A mismatched snapshot must neither affect the current key's
		// balance nor serve as evidence that another Send is safe.
		if run.IsObject() {
			blockResend(original, "snapshot_mismatch")
		}
		return usage, original
	}
	status := strings.TrimPrefix(strings.ToUpper(run.Get("status").String()), "RUN_LIFECYCLE_STATUS_")
	code, msg := sdkFailureFields(run)
	if status == "ERROR" || status == "FAILED" {
		// Never add a cumulative snapshot to already reported steps.
		if usage == nil || usage.TotalTokens == 0 {
			if confirmed, ok := usageFromNode(run.Get("usage")); ok {
				usage = confirmed
			}
		}
		if code == "" && msg == "" && !run.Get("usage").Exists() {
			return usage, original
		}
	}
	// Also block a new Send on conflicting status or ambiguous metering.
	// A snapshot never substitutes for a successful terminal response.
	detail := cursorcloud.IncludedStreamFailure(cursorcloud.IncludedStageTerminal, "sdk_snapshot", status, frames,
		cursorcloud.ProviderError(http.StatusOK, code, msg))
	if f, ok := cursorcloud.IncludedFailureOf(original); ok && f.RetryBlocked != "" {
		blockResend(detail, f.RetryBlocked)
	} else if run.Get("usage").Exists() && usage == nil {
		blockResend(detail, "incomplete_usage")
	}
	return usage, detail
}
