package cursorincluded

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/stretchr/testify/require"
)

func TestCursorIncludedFailureSources(t *testing.T) {
	for _, tc := range []struct {
		name, frame, source, category, code string
		hint                                bool
	}{
		{"context", `{"result":{"result":{"status":"ERROR","error":{"code":"context_length_exceeded","message":"private-prompt"}}}}`, "sdk_result", "context_length", "context_length_exceeded", false},
		{"status", `{"sdkMessage":{"type":"status","message":{"status":"ERROR","errorCode":"permission_denied","message":"private-user"}}}`, "sdk_status", "permission_denied", "permission_denied", false},
		{"no status", `{"sdkMessage":{"type":"status","message":{"errorCode":"invalid_api_key"}}}`, "sdk_status", "authentication", "invalid_api_key", false},
		{"sdk error", `{"sdkMessage":{"type":"error","message":{"code":"invalid_argument","message":"maximum context length exceeded: private-input"}}}`, "sdk_message_error", "context_length", "invalid_argument", true},
		{"status code", `{"sdkMessage":{"type":"status","message":{"status":"ERROR","code":"unavailable"}}}`, "sdk_status", "unavailable", "unavailable", false},
		{"nested text", `{"result":{"result":{"status":"ERROR","error":"connection reset: private-host"}}}`, "sdk_result", "sdk_transport", "", true},
		{"busy", `{"error":{"code":"internal","message":"model is busy: private-key"}}`, "sdk_error_event", "overloaded", "internal", true},
		{"model", `{"result":{"status":"FAILED","error_code":"MODEL_NOT_FOUND","error_message":"private-model"}}`, "sdk_result", "model", "model_not_found", false},
		{"tools", `{"error":{"code":"tool_execution_error","message":"private-command"}}`, "sdk_error_event", "tool_error", "tool_execution_error", false},
		{"timeout", `{"result":{"status":"RUN_LIFECYCLE_STATUS_TIMED_OUT"}}`, "sdk_result", "timeout", "", false},
		{"canceled", `{"result":{"status":"CANCELLED"}}`, "sdk_result", "canceled", "", false},
		{"running", `{"result":{"status":"RUNNING"}}`, "sdk_result", "incomplete_run", "", false},
		{"unknown", `{"result":{"status":"private-status","errorCode":"sk-private-credential","errorMessage":"private-data"}}`, "sdk_result", "unclassified", "unrecognized", false},
		{"internal", `{"error":{"code":"internal","message":"private-info"}}`, "sdk_error_event", "sdk_internal", "internal", false},
		{"quota", `{"result":{"status":"ERROR","errorMessage":"You're out of usage."}}`, "sdk_result", "quota_exhausted", "insufficient_quota", false},
		{"hint only", `{"result":{"status":"ERROR","errorMessage":"Too many requests"}}`, "sdk_result", "rate_limit_hint", "", true},
		{"usage plan", `{"result":{"status":"ERROR","errorCode":"usage_limit_exceeded","errorMessage":"On-demand usage is required"}}`, "sdk_result", "billing_required", "usage_limit_exceeded", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, _, _, _, err := finishFromFrames([][]byte{[]byte(tc.frame)})
			f, ok := cursorcloud.IncludedFailureOf(err)
			require.True(t, ok, "unclassified failure: %v", err)
			require.Equal(t, cursorcloud.IncludedStageTerminal, f.Stage)
			require.Equal(t, tc.source, f.Source)
			require.Equal(t, tc.category, f.Category)
			require.Equal(t, tc.code, f.ProviderCode)
			require.Equal(t, tc.hint, f.MessageHint)
			require.Equal(t, 200, f.HTTPStatus)
			require.Equal(t, 1, f.Frames)
			var he *cursorcloud.HTTPError
			require.ErrorAs(t, err, &he)
			require.Equal(t, tc.category == "quota_exhausted", he.Exhausted())
			require.False(t, he.RateLimited())
			data, jsonErr := json.Marshal(f)
			require.NoError(t, jsonErr)
			require.NotContains(t, string(data)+err.Error()+he.Error(), "private")
		})
	}
}

func TestCursorIncludedBridgeDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, create, terminal, trailer, source, category string
		stage                                             cursorcloud.IncludedFailureStage
		status                                            int
	}{
		{"create rejected", `{"error":{"code":"permission_denied","message":"private"}}`, "", "", "bridge_http", "permission_denied", cursorcloud.IncludedStageCreateAgent, 403},
		{"create in-band", `{"code":"unauthenticated","message":"private"}`, "", "", "bridge_http", "authentication", cursorcloud.IncludedStageCreateAgent, 200},
		{"send rejected", "", "", "", "bridge_http", "unavailable", cursorcloud.IncludedStageSend, 503},
		{"trailer only", "", "", `{"error":{"code":"unavailable","message":"private"}}`, "connect_trailer", "unavailable", cursorcloud.IncludedStageConnectRead, 200},
		{"preserve cause", "", `{"result":{"status":"ERROR","errorCode":"invalid_model"}}`, `{"error":{"code":"internal","message":"private"}}`, "sdk_result", "model", cursorcloud.IncludedStageTerminal, 200},
		{"rate limit", "", `{"result":{"status":"ERROR","errorCode":"resource_exhausted"}}`, `{"error":{"code":"internal"}}`, "sdk_result", "rate_limited", cursorcloud.IncludedStageTerminal, 200},
		{"missing text", "", `{"result":{"status":"FINISHED"}}`, `{}`, "sdk_result", "empty_result", cursorcloud.IncludedStageTerminal, 200},
		{"missing usage", "", `{"result":{"status":"FINISHED","text":"ok"}}`, `{}`, "sdk_result", "usage_missing", cursorcloud.IncludedStageUsage, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				switch req.URL.Path {
				case "/sdk.v1.SdkAgentService/CreateAgent":
					if tc.create != "" {
						w.WriteHeader(tc.status)
						_, _ = io.WriteString(w, tc.create)
						return
					}
					_, _ = io.WriteString(w, `{"agentId":"agent"}`)
				case "/sdk.v1.SdkAgentService/Send":
					if tc.status != 200 {
						http.Error(w, "private", tc.status)
						return
					}
					if tc.terminal != "" {
						writeFrame(w, 0, []byte(tc.terminal))
					}
					writeFrame(w, 2, []byte(tc.trailer))
				case "/sdk.v1.SdkAgentService/CloseAgent":
					_, _ = io.WriteString(w, `{}`)
				default:
					t.Errorf("unexpected path %q", req.URL.Path)
				}
			}))
			defer srv.Close()
			_, _, err := runAt(t.Context(), bridgeEndpoint{url: srv.URL, http: srv.Client()}, "private-upstream", cursorcloud.CreateAgentRequest{
				Model: &cursorcloud.ModelSelection{ID: "grok-4.6"}, Prompt: cursorcloud.Prompt{Text: "private-prompt"},
			}, nil, nil)
			f, ok := cursorcloud.IncludedFailureOf(err)
			require.True(t, ok, "got %v", err)
			require.Equal(t, tc.stage, f.Stage)
			require.Equal(t, tc.source, f.Source)
			require.Equal(t, tc.category, f.Category)
			require.Equal(t, tc.status, f.HTTPStatus)
			require.NotContains(t, err.Error(), "private")
			if tc.category == "rate_limited" {
				var feedback *cursorcloud.HTTPError
				require.ErrorAs(t, err, &feedback)
				require.True(t, feedback.RateLimited())
				require.False(t, feedback.Exhausted())
			}
		})
	}
}

func TestCursorIncludedFrameDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		data             []byte
		source, category string
	}{
		{[]byte{0, 0}, "connect_header", "stream_interrupted"},
		{[]byte{0, 0, 0, 0, 4, '{'}, "connect_payload", "stream_interrupted"},
		{[]byte{0, 1, 0, 0, 0}, "connect_protocol", "frame_too_large"},
		{[]byte{0, 0, 0, 0, 1, '{'}, "connect_protocol", "bridge_protocol"},
	} {
		_, _, err := readConnectFrames(bytes.NewReader(tc.data), nil)
		f, ok := cursorcloud.IncludedFailureOf(err)
		require.True(t, ok)
		require.Equal(t, tc.source, f.Source)
		require.Equal(t, tc.category, f.Category)
	}
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled, errors.New("private startup paths and keys")} {
		err := cursorcloud.WrapIncludedFailure(cursorcloud.IncludedStageConfiguration, "bridge_startup", cause)
		require.ErrorIs(t, err, cause)
		require.NotContains(t, err.Error(), "private")
	}
	_, _, _, _, _, err := finishFromFrames([][]byte{
		[]byte(`{"sdkMessage":{"type":"status","message":{"errorCode":"ERROR_CODE_UNSPECIFIED","error":{}}}}`),
		[]byte(`{"sdkMessage":{"type":"status","message":{"status":"RUNNING","message":"waiting for rate limit"}}}`),
		[]byte(`{"result":{"status":"FINISHED","errorCode":"UNSPECIFIED","error":{},"text":"invalid API key"}}`),
	})
	require.NoError(t, err)
	require.False(t, strings.Contains(bridgeError(502, []byte(`{"code":"sk-private-key"}`)).Error(), "private"))
}
