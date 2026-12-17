package cursorincluded

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

// Use the production RunObserved (including live MCP callbacks and the
// checkpoint claim), replacing only the external, billable SDK transport.
func InstallReplayBridgeForTest(t *testing.T, terminal string, calls int) *atomic.Int32 {
	return installArgumentBridge(t, terminal, calls, "{}", false)
}

// Use real Connect envelopes, the SDK reducer and the tool-worker boundary.
// A slow CloseAgent must not publish a prefix after Send already failed.
func InstallInferenceBridgeForTest(t *testing.T, mode string) *atomic.Int32 {
	t.Helper()
	prev, done := bridgeEP, bridgeDone
	t.Cleanup(func() { bridgeEP, bridgeDone = prev, done })
	var sends atomic.Int32
	bridgeDone = make(chan struct{})
	bridgeEP = bridgeEndpoint{url: "http://bridge.invalid", http: &http.Client{Transport: cursorTurnTransport(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch strings.TrimPrefix(req.URL.Path, "/sdk.v1.SdkAgentService/") {
		case "CreateAgent":
			w.WriteString(`{"agentId":"inference-agent"}`)
		case "Send":
			frame := func(raw string) { writeFrame(w, 0, []byte(raw)) }
			if sends.Add(1) == 1 || mode == "twice" {
				frame(`{"sdkMessage":{"type":"status","message":{"status":"RUNNING"}}}`)
				if mode == "short" || mode == "slow_close" {
					frame(`{"interactionUpdate":{"type":"thinking-delta","update":{"text":"` + strings.Repeat("旧", 85) + `"}}}`)
					frame(`{"interactionUpdate":{"type":"text-delta","update":{"text":"` + strings.Repeat("旧", 32) + `"}}}`)
					for range 70 {
						frame(`{}`)
					}
				} else {
					frame(`{}`)
				}
				if strings.HasPrefix(mode, "unknown_") {
					frame(`{"result":{"status":"ERROR","errorCode":"private-sdk-code"}}`)
				} else {
					frame(`{"sdkMessage":{"type":"status","message":{"status":"ERROR"}}}`)
				}
				frame(`{"done":{"runId":"r","agentId":"inference-agent"}}`)
			} else {
				frame(`{"result":{"status":"FINISHED","runId":"recovered","text":"final-answer","usage":{"inputTokens":99,"outputTokens":8}}}`)
			}
			if mode != "eof" {
				writeFrame(w, 2, []byte(`{}`))
			}
		case "GetRun":
			if mode == "unknown_transient" {
				w.WriteString(`{"run":{"runId":"r","agentId":"inference-agent","status":"ERROR","errorCode":"service_unavailable"}}`)
			} else if mode == "unknown_denied" {
				w.WriteString(`{"run":{"runId":"r","agentId":"inference-agent","status":"ERROR","errorCode":"permission_denied"}}`)
			} else if mode == "metered" || mode == "unknown_metered" {
				w.WriteString(`{"run":{"runId":"r","agentId":"inference-agent","status":"ERROR","usage":{"inputTokens":92,"outputTokens":4}}}`)
			} else {
				w.WriteString(`{"run":{"runId":"r","agentId":"inference-agent","status":"ERROR"}}`)
			}
		case "CloseAgent":
			if mode == "slow_close" && sends.Load() == 1 {
				time.Sleep(2200 * time.Millisecond)
			}
			w.WriteString(`{}`)
		default:
			t.Errorf("unexpected RPC: %s", req.URL.Path)
		}
		return w.Result(), nil
	})}}
	return &sends
}

func InstallArgumentBridgeForTest(t *testing.T, isolated bool) *atomic.Int32 {
	return installArgumentBridge(t, `{"result":{"runId":"original","status":"FINISHED","text":"live-answer","usage":{"inputTokens":10,"outputTokens":2}}}`, 1, `{"limit":2,"path":"original-private"}`, isolated)
}

func installArgumentBridge(t *testing.T, terminal string, calls int, args string, isolated bool) *atomic.Int32 {
	return InstallToolBridgeFixture(t, terminal, calls, args, isolated, "actual-result")
}

func InstallToolBridgeFixture(t *testing.T, terminal string, calls int, args string, isolated bool, expected string) *atomic.Int32 {
	t.Helper()
	prev, done := bridgeEP, bridgeDone
	t.Cleanup(func() { bridgeEP, bridgeDone = prev, done })
	var sends atomic.Int32
	const agent = "replay-test-agent"
	bridgeDone = make(chan struct{})
	bridgeEP = bridgeEndpoint{url: "http://bridge.invalid", http: &http.Client{Transport: cursorTurnTransport(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		switch {
		case strings.HasSuffix(req.URL.Path, "/CreateAgent"):
			if isolated && sends.Load() != 0 {
				raw, _ := io.ReadAll(req.Body)
				if gjson.GetBytes(raw, "options.tools.names").Raw != "[]" || gjson.GetBytes(raw, "options.local.customTools").Exists() {
					t.Error("isolated answer enabled tools")
				}
				w.WriteString(`{"agentId":"isolated-agent"}`)
				break
			}
			w.WriteString(`{"agentId":"` + agent + `"}`)
		case strings.HasSuffix(req.URL.Path, "/Send"):
			if sends.Add(1) == 1 {
				r, ok := activeAgents.Load(agent)
				if !ok {
					t.Error("missing SDK callback")
					return nil, http.ErrAbortHandler
				}
				for range calls {
					out, err := r.(*toolRun).invoke(req.Context(), "lookup", args)
					if isolated {
						if err == nil || out != "" {
							t.Error("unverified output reached the old callback")
						}
						return nil, http.ErrAbortHandler
					}
					if err != nil || out != expected {
						t.Errorf("unexpected tool delivery: %v", err)
						return nil, http.ErrAbortHandler
					}
				}
				for _, frame := range strings.Split(terminal, "\n") {
					writeFrame(w, 0, []byte(frame))
				}
			} else {
				if isolated {
					if _, ok := activeAgents.Load("isolated-agent"); ok {
						t.Error("isolated answer registered a callback")
					}
					n, _, err := readConnectFrames(req.Body, func(frame []byte) error {
						text := gjson.GetBytes(frame, "message.text").String()
						if !strings.Contains(text, "private-question") || strings.Count(text, "actual-result") != 1 ||
							(args != "{}" && !strings.Contains(text, "unverified")) || strings.Contains(text, "changed-private") || strings.Contains(text, "original-private") {
							t.Error("unsafe isolated prompt")
						}
						return nil
					})
					if err != nil || n != 1 {
						t.Error("missing isolated request")
					}
				} else if _, ok := activeAgents.Load(agent); ok {
					t.Error("a later Send must not have any client tools")
				}
				writeFrame(w, 0, []byte(`{"result":{"runId":"answer2","status":"FINISHED","text":"continued","usage":{"inputTokens":3,"outputTokens":1,"totalTokens":4}}}`))
			}
			writeFrame(w, 2, []byte(`{}`))
		default:
			w.WriteString(`{}`)
		}
		return w.Result(), nil
	})}}
	return &sends
}
