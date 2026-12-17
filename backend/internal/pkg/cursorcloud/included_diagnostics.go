package cursorcloud

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
)

// IncludedFailureStage identifies the phase in which the local Cursor SDK
// bridge failed. Keep these values stable: they are written to request
// diagnostics and are intended for dashboards and alert grouping.
type IncludedFailureStage string

const (
	IncludedStageCreateAgent   IncludedFailureStage = "create_agent"
	IncludedStageSend          IncludedFailureStage = "send"
	IncludedStageConnectRead   IncludedFailureStage = "connect_read"
	IncludedStageTerminal      IncludedFailureStage = "terminal_result"
	IncludedStageUsage         IncludedFailureStage = "usage"
	IncludedStageToolCallback  IncludedFailureStage = "tool_callback"
	IncludedStageConfiguration IncludedFailureStage = "configuration"
)

// IncludedFailure is the safe, structured explanation of an Included bridge
// failure. It deliberately excludes provider message text, request bodies,
// credentials, prompts and tool arguments.
type IncludedFailure struct {
	Stage        IncludedFailureStage `json:"stage"`
	Source       string               `json:"source"`
	HTTPStatus   int                  `json:"bridge_http_status,omitempty"`
	ProviderCode string               `json:"provider_code,omitempty"`
	Category     string               `json:"category"`
	SDKStatus    string               `json:"sdk_status,omitempty"`
	Frames       int                  `json:"frames"`
	MessageHint  bool                 `json:"message_hint,omitempty"`
	ReadFailed   bool                 `json:"stream_read_failed,omitempty"`
	RetryBlocked string               `json:"retry_blocked,omitempty"` // fixed reason only; never provider text
}

func (f IncludedFailure) String() string {
	parts := []string{
		"stage=" + string(f.Stage),
		"source=" + f.Source,
		"category=" + f.Category,
	}
	if f.HTTPStatus > 0 {
		parts = append(parts, fmt.Sprintf("bridge_http_status=%d", f.HTTPStatus))
	}
	if f.ProviderCode != "" {
		parts = append(parts, "provider_code="+f.ProviderCode)
	}
	if f.SDKStatus != "" {
		parts = append(parts, "sdk_status="+f.SDKStatus)
	}
	return strings.Join(parts, " ")
}

// IncludedError is the error boundary for the local SDK bridge. Error() is
// safe to expose to an API client and to request history; the cause remains
// available to server-side errors.As callers for HTTPError classification.
type IncludedError struct {
	Failure IncludedFailure
	cause   error
}

func (e *IncludedError) Error() string {
	if e == nil {
		return "Cursor Included bridge failed"
	}
	return "Cursor Included bridge failed (" + e.Failure.String() + ")"
}

func (e *IncludedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func IncludedFailureOf(err error) (IncludedFailure, bool) {
	var included *IncludedError
	if !errors.As(err, &included) || included == nil {
		return IncludedFailure{}, false
	}
	return included.Failure, true
}

// WrapIncludedFailure adds the phase/source without replacing a previously
// classified provider error. The original error remains discoverable through
// errors.As, including quota and rate-limit handling.
func WrapIncludedFailure(stage IncludedFailureStage, source string, err error) error {
	if err == nil {
		return nil
	}
	if _, ok := IncludedFailureOf(err); ok {
		return err
	}
	f := IncludedFailure{Stage: stage, Source: source}
	var provider *HTTPError
	var network net.Error
	if errors.As(err, &provider) && provider != nil {
		f.HTTPStatus = provider.Status
		f.ProviderCode = provider.diagnosticCode
		if f.ProviderCode == "" && provider.Code != "" {
			f.ProviderCode, _ = includedProviderLabels(provider.Code, "")
		}
		_, codeOnly := includedProviderLabels(f.ProviderCode, "")
		f.Category = httpErrorCategory(provider, codeOnly)
		f.MessageHint = provider.diagnosticHint != "" && f.Category == provider.diagnosticHint && codeOnly != f.Category
	} else if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &network) && network.Timeout()) {
		f.Category = "timeout"
	} else if errors.Is(err, context.Canceled) {
		f.Category = "canceled"
	} else if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		f.Category = "stream_interrupted"
	} else if network != nil {
		f.Category = "bridge_transport"
	} else {
		f.Category = classifyIncludedErrorText(err.Error())
	}
	return &IncludedError{Failure: f, cause: err}
}

// IncludedStreamFailure is used only after the bridge accepted Send. Its
// HTTP 200 is the Connect envelope, not the outcome of the model request.
func IncludedStreamFailure(stage IncludedFailureStage, source, status string, frames int, err error) error {
	err = WrapIncludedFailure(stage, source, err)
	f, ok := IncludedFailureOf(err)
	if !ok {
		return err
	}
	f.HTTPStatus, f.Frames = http.StatusOK, frames
	switch s := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(status)), "RUN_LIFECYCLE_STATUS_"); s {
	case "CANCELED", "CANCELLED", "ABORTED", "STOPPED":
		f.SDKStatus = s
		if f.Category == "unclassified" {
			f.Category = "canceled"
		}
	case "TIMEOUT", "TIMED_OUT":
		f.SDKStatus = s
		if f.Category == "unclassified" {
			f.Category = "timeout"
		}
	case "RUNNING", "PENDING", "CREATED", "STARTING", "IN_PROGRESS", "WAITING":
		f.SDKStatus = s
		if f.Category == "unclassified" {
			f.Category = "incomplete_run"
		}
	case "ERROR", "FAILED", "FINISHED", "COMPLETED", "":
		f.SDKStatus = s
	default:
		f.SDKStatus = "unrecognized"
	}
	return &IncludedError{Failure: f, cause: err}
}

func httpErrorCategory(e *HTTPError, codeOnly string) string {
	if e.Exhausted() {
		return "quota_exhausted"
	}
	if e.OnDemandRequired {
		return "billing_required"
	}
	if e.RateLimited() {
		return "rate_limited"
	}
	if e.diagnosticHint != "" {
		return e.diagnosticHint
	}
	if codeOnly != "" {
		return codeOnly
	}
	switch e.Status {
	case http.StatusUnauthorized:
		return "authentication"
	case http.StatusForbidden:
		return "permission_denied"
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return "invalid_request"
	case http.StatusRequestTimeout, http.StatusGatewayTimeout:
		return "timeout"
	case http.StatusServiceUnavailable:
		return "unavailable"
	case http.StatusRequestEntityTooLarge:
		return "request_too_large"
	}
	if e.Status >= 500 {
		return "provider_http_error"
	}
	if e.Status >= 400 {
		return "provider_request_error"
	}
	return "unclassified"
}

// Treat even a syntactically valid code as untrusted: a token, user name or
// project name can look exactly like an error code. Only map known literals.
// Message matches are diagnostic hints only, not quota/limiting decisions.
func includedProviderLabels(code, message string) (string, string) {
	code = strings.ToLower(strings.TrimSpace(code))
	switch code {
	case "unauthorized", "invalid_api_key", "unauthenticated", "authentication_error", "authentication_failed":
		return code, "authentication"
	case "forbidden", "permission_denied", "insufficient_permissions", "permission_error":
		return code, "permission_denied"
	case "invalid_model", "model_not_found", "model_not_supported", "unsupported_model", "model_unavailable":
		return code, "model"
	case "context_length_exceeded", "context_window_exceeded", "prompt_too_long", "token_limit_exceeded":
		return code, "context_length"
	case "deadline_exceeded", "request_timeout", "timeout":
		return code, "timeout"
	case "canceled", "cancelled", "aborted":
		return code, "canceled"
	case "overloaded", "overloaded_error", "server_is_overloaded", "model_overloaded":
		return code, "overloaded"
	case "unavailable", "service_unavailable":
		return code, "unavailable"
	case "tool_error", "tool_call_failed", "tool_execution_error", "invalid_tool_arguments":
		return code, "tool_error"
	case "content_filter", "content_policy_violation", "safety_error":
		return code, "content_policy"
	case "usage_limit_exceeded", "rate_limit_exceeded", "resource_exhausted", "insufficient_quota",
		"quota_exhausted", "insufficient_credits", "credits_exhausted", "spending_limit_exceeded":
		return code, ""
	case "internal", "internal_error", "unknown", "server_error", "upstream_error", "not_found",
		"invalid_argument", "invalid_request", "invalid_request_error", "bad_request", "failed_precondition",
		"unimplemented", "data_loss", "out_of_range", "already_exists":
		// The envelope often only says "internal". Check explicit error text.
	case "":
	default:
		code = "unrecognized"
	}
	msg := strings.ToLower(message)
	switch {
	case strings.Contains(msg, "context length exceeded"), strings.Contains(msg, "maximum context length"),
		strings.Contains(msg, "exceeds the context window"), strings.Contains(msg, "prompt is too long"),
		strings.Contains(msg, "context_length_exceeded"), strings.Contains(msg, "context window exceeded"):
		return code, "context_length"
	case strings.Contains(msg, "invalid api key"), strings.Contains(msg, "api key is invalid"), strings.Contains(msg, "unauthenticated"):
		return code, "authentication"
	case strings.Contains(msg, "permission denied"), strings.Contains(msg, "access denied"):
		return code, "permission_denied"
	case strings.Contains(msg, "model not found"), strings.Contains(msg, "model is not supported"):
		return code, "model"
	case strings.Contains(msg, "deadline exceeded"), strings.Contains(msg, "timed out"), strings.Contains(msg, "timeout"):
		return code, "timeout"
	case strings.Contains(msg, "overloaded"), strings.Contains(msg, "at capacity"), strings.Contains(msg, "model is busy"):
		return code, "overloaded"
	case strings.Contains(msg, "connection reset"), strings.Contains(msg, "connection refused"), strings.Contains(msg, "socket hang up"):
		return code, "sdk_transport"
	case strings.Contains(msg, "temporarily unavailable"), strings.Contains(msg, "service unavailable"):
		return code, "unavailable"
	case strings.Contains(msg, "tool call failed"), strings.Contains(msg, "tool execution failed"):
		return code, "tool_error"
	case strings.Contains(msg, "rate limit"), strings.Contains(msg, "too many requests"):
		return code, "rate_limit_hint"
	}
	switch code {
	case "invalid_argument", "invalid_request", "invalid_request_error", "bad_request", "failed_precondition":
		return code, "invalid_request"
	case "internal", "internal_error", "server_error":
		return code, "sdk_internal"
	}
	return code, ""
}

func classifyIncludedErrorText(text string) string {
	text = strings.ToLower(text)
	switch {
	case strings.Contains(text, "timeout"), strings.Contains(text, "timed out"), strings.Contains(text, "deadline"):
		return "timeout"
	case strings.Contains(text, "bridge binary"):
		return "bridge_binary"
	case strings.Contains(text, "start included bridge"):
		return "bridge_startup"
	case strings.Contains(text, "missing cursor api key"):
		return "authentication"
	case strings.Contains(text, "requires an explicit model"):
		return "model"
	case strings.Contains(text, "empty prompt"), strings.Contains(text, "inline image"), strings.Contains(text, "included image"):
		return "invalid_request"
	case strings.Contains(text, "did not return an agent id"):
		return "missing_agent_id"
	case strings.Contains(text, "without text"):
		return "empty_result"
	case strings.Contains(text, "capacity reached"):
		return "tool_capacity"
	case strings.Contains(text, "required tool_choice"):
		return "tool_required"
	case strings.Contains(text, "frame is too large"):
		return "frame_too_large"
	case strings.Contains(text, "usage"):
		return "usage_missing"
	case strings.Contains(text, "connect"), strings.Contains(text, "dial"), strings.Contains(text, "eof"):
		return "bridge_transport"
	case strings.Contains(text, "frame"), strings.Contains(text, "decode"), strings.Contains(text, "json"):
		return "bridge_protocol"
	default:
		return "bridge_error"
	}
}
