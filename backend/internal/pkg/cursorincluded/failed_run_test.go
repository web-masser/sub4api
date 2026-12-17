package cursorincluded

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/stretchr/testify/require"
)

func TestCursorUnknownResultInspectionGuards(t *testing.T) {
	for _, tc := range []struct {
		name     string
		snapshot string
	}{
		{"partial_usage", `"status":"ERROR","errorCode":"internal","usage":{"inputTokens":7}`},
		{"original_partial", `"status":"FAILED","errorCode":"service_unavailable"`},
		{"hint_only", `"status":"FAILED","errorMessage":"service unavailable"`},
		{"conflict", `"status":"FINISHED","errorCode":"internal"`},
		{"policy", `"status":"FAILED","errorCode":"content_filter"`},
		{"unresolved", `"status":"ERROR","errorCode":"private"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ep := bridgeEndpoint{url: "http://bridge.invalid", http: &http.Client{Transport: cursorTurnTransport(func(req *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				w.WriteString(`{"run":{"runId":"r","agentId":"a",` + tc.snapshot + `}}`)
				return w.Result(), nil
			})}}
			original := cursorcloud.IncludedStreamFailure(cursorcloud.IncludedStageTerminal, "sdk_result", "ERROR", 4, cursorcloud.ProviderError(200, "private", ""))
			if tc.name == "original_partial" {
				blockResend(original, "incomplete_usage")
			}
			u, err := ep.inspectFailedRun(t.Context(), "a", "r", nil, original, 4)
			require.Error(t, err)
			require.NotContains(t, err.Error(), "private")
			require.Nil(t, u)
			_, retryable := BareInferenceFailure(err)
			require.False(t, retryable)
		})
	}
}

func TestCursorFailedRunInspection(t *testing.T) {
	for _, mode := range []string{"bare", "no_rpc", "wrong_run", "wrong_agent", "permission", "metered", "steps", "running", "no_trailer", "no_id", "late_code", "zero_then_confirmed", "partial_then_confirmed", "partial_only"} {
		t.Run(mode, func(t *testing.T) {
			var paths []string
			ep := bridgeEndpoint{url: "http://bridge.invalid", http: &http.Client{Transport: cursorTurnTransport(func(req *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				name := strings.TrimPrefix(req.URL.Path, "/sdk.v1.SdkAgentService/")
				paths = append(paths, name)
				switch name {
				case "CreateAgent":
					w.WriteString(`{"agentId":"a"}`)
				case "Send":
					writeFrame(w, 0, []byte(`{"sdkMessage":{"type":"status","message":{"status":"RUNNING"}}}`))
					if mode == "steps" {
						writeFrame(w, 0, []byte(`{"interactionUpdate":{"type":"model-call-completed","update":{"usage":{"inputTokens":5,"outputTokens":2}}}}`))
					}
					if mode == "zero_then_confirmed" {
						writeFrame(w, 0, []byte(`{"sdkMessage":{"type":"usage","message":{"inputTokens":0,"outputTokens":0}}}`))
					}
					if strings.HasPrefix(mode, "partial_") {
						writeFrame(w, 0, []byte(`{"sdkMessage":{"type":"usage","message":{"inputTokens":10}}}`))
					}
					writeFrame(w, 0, []byte(`{"sdkMessage":{"type":"status","message":{"status":"ERROR"}}}`))
					if mode == "late_code" {
						writeFrame(w, 0, []byte(`{"result":{"status":"ERROR","errorCode":"private-code"}}`))
					}
					if mode != "no_id" {
						writeFrame(w, 0, []byte(`{"done":{"runId":"r","agentId":"a"}}`))
					}
					if mode != "no_trailer" {
						writeFrame(w, 2, []byte(`{}`))
					}
				case "GetRun":
					raw, err := io.ReadAll(req.Body)
					require.NoError(t, err)
					require.JSONEq(t, `{"runId":"r","options":{"agentId":"a","runtime":"RUNTIME_LOCAL"}}`, string(raw))
					switch mode {
					case "no_rpc":
						http.Error(w, "private-lookup", 404)
					case "wrong_run":
						w.WriteString(`{"run":{"runId":"other","agentId":"a","status":"ERROR","errorCode":"permission_denied"}}`)
					case "wrong_agent":
						w.WriteString(`{"run":{"runId":"r","agentId":"other","status":"ERROR","errorCode":"permission_denied"}}`)
					case "permission":
						w.WriteString(`{"run":{"runId":"r","agentId":"a","status":"RUN_LIFECYCLE_STATUS_ERROR","errorCode":"permission_denied","errorMessage":"private"}}`)
					case "metered", "steps", "zero_then_confirmed", "partial_then_confirmed":
						w.WriteString(`{"run":{"runId":"r","agentId":"a","status":"ERROR","usage":{"inputTokens":10,"outputTokens":1}}}`)
					case "running":
						w.WriteString(`{"run":{"runId":"r","agentId":"a","status":"RUNNING"}}`)
					default:
						w.WriteString(`{"run":{"runId":"r","agentId":"a","status":"ERROR"}}`)
					}
				case "CloseAgent":
					w.WriteString(`{}`)
				}
				return w.Result(), nil
			})}}
			run, u, err := runAt(t.Context(), ep, "private-key", cursorcloud.CreateAgentRequest{
				Responses: true, Model: &cursorcloud.ModelSelection{ID: "grok-4.6"}, Prompt: cursorcloud.Prompt{Text: "private-input"},
			}, nil, func(Delta) error { return nil })
			require.Error(t, err)
			require.NotContains(t, err.Error(), "private")
			f, bare := BareInferenceFailure(err)
			require.Equal(t, mode == "no_id" || mode == "bare" || mode == "no_rpc", bare)
			if mode == "no_id" || mode == "no_trailer" {
				require.Equal(t, []string{"CreateAgent", "Send", "CloseAgent"}, paths)
			} else {
				require.Equal(t, []string{"CreateAgent", "Send", "GetRun", "CloseAgent"}, paths)
				require.Equal(t, "r", run.ID)
			}
			switch mode {
			case "no_trailer":
				require.True(t, f.ReadFailed)
			case "wrong_run", "wrong_agent":
				require.Equal(t, "snapshot_mismatch", f.RetryBlocked)
				require.Empty(t, f.ProviderCode)
				require.Nil(t, u)
			case "permission":
				require.Equal(t, "permission_denied", f.Category)
			case "metered", "zero_then_confirmed", "partial_then_confirmed":
				require.NotNil(t, u)
				require.Equal(t, 11, u.TotalTokens)
			case "steps":
				require.Equal(t, 7, u.TotalTokens)
			case "late_code":
				require.Equal(t, "unrecognized", f.ProviderCode)
			default:
				require.Nil(t, u)
			}
		})
	}
}
