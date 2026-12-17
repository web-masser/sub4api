package cursorincluded

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
)

func TestCursorIncludedQuotaAndBackoff(t *testing.T) {
	for _, tc := range []struct {
		body           string
		disabled, rate bool
	}{
		{`{"error":{"code":"insufficient_quota","message":"private-value"}}`, true, false},
		{`{"code":"resource_exhausted","message":"private-value"}`, false, true},
		{`{"error":{"code":"usage_limit_exceeded","message":"on-demand usage is required private-value"}}`, false, false},
	} {
		resp := &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": []string{"12"}}}
		err := bridgeResponseError(resp, []byte(tc.body))
		var e *cursorcloud.HTTPError
		if !errors.As(err, &e) || e.Exhausted() != tc.disabled || e.RateLimited() != tc.rate || e.RetryAfter != 12*time.Second {
			t.Fatalf("unexpected Included feedback: %v", err)
		}
		if strings.Contains(err.Error(), "private-value") {
			t.Fatal("bridge error disclosed its upstream body")
		}
	}
	_, _, _, _, _, err := finishFromFrames([][]byte{
		[]byte(`{"result":{"result":{"status":"ERROR","errorCode":"insufficient_quota","errorMessage":"private-value"}}}`),
	})
	var e *cursorcloud.HTTPError
	if !errors.As(err, &e) || !e.Exhausted() || strings.Contains(e.Error(), "private-value") {
		t.Fatalf("unexpected terminal SDK error: %v", err)
	}
}

func TestCursorIncludedOutOfUsageWithoutQuotaCode(t *testing.T) {
	const notice = "Increase limits for faster responses You're out of usage. Switch to Auto or Composer 2.5, or ask your admin to increase your limit to continue."
	cases := map[string]error{
		"http_502": bridgeResponseError(&http.Response{StatusCode: 502}, []byte(`{"error":{"code":"upstream_error","message":"`+notice+`"}}`)),
		"connect":  bridgeError(200, []byte(`{"error":{"code":"resource_exhausted","message":"`+notice+`"}}`)),
	}
	for name, frames := range map[string][][]byte{
		"no_status_enum": {[]byte(`{"sdkMessage":{"type":"status","message":{"message":"` + notice + `"}}}`)},
		"no_result_enum": {[]byte(`{"result":{"result":{"errorMessage":"` + notice + `"}}}`)},
		"sdk_status":     {[]byte(`{"sdkMessage":{"type":"status","message":{"status":"ERROR","message":"` + notice + `"}}}`)},
		"sdk_result":     {[]byte(`{"result":{"result":{"status":"ERROR","errorMessage":"` + notice + `"}}}`)},
	} {
		_, _, _, _, _, cases[name] = finishFromFrames(frames)
	}
	for name, err := range cases {
		var e *cursorcloud.HTTPError
		if !errors.As(err, &e) || !e.Exhausted() || e.RateLimited() || strings.Contains(e.Error(), notice) {
			t.Errorf("%s: expected a redacted, confirmed quota error, got %v", name, err)
		}
	}
	_, _, _, _, _, err := finishFromFrames([][]byte{
		[]byte(`{"sdkMessage":{"type":"assistant","message":{"content":[{"type":"text","text":"` + notice + `"}]}}}`),
		[]byte(`{"result":{"status":"FINISHED","text":"` + notice + `"}}`),
	})
	if err != nil {
		t.Fatalf("assistant content is not provider feedback: %v", err)
	}
}

func TestUsesIncludedOnlyForFirstPartyGrok(t *testing.T) {
	for _, model := range []string{"grok-4.7", "grok-4.6", "Grok-4.5"} {
		if !UsesIncluded(model) {
			t.Fatalf("%s should use the included channel", model)
		}
	}
	if UsesIncluded("composer-2.5") || UsesIncluded("claude-opus-4.5") {
		t.Fatal("third-party and composer models stay off this switch")
	}
	params := IncludedParams("grok-4.7")
	if len(params) != 3 || params[0].Value != "256k" || params[1].Value != "medium" || params[2].Value != "false" {
		t.Fatalf("grok-4.7 included params = %+v", params)
	}
}

func TestCursorIncludedTerminalQuotaSurvivesGenericConnectTrailer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sdk.v1.SdkAgentService/CreateAgent":
			_, _ = io.WriteString(w, `{"agentId":"test-agent"}`)
		case "/sdk.v1.SdkAgentService/Send":
			writeFrame(w, 0, []byte(`{"result":{"status":"ERROR","errorMessage":"You're out of usage."}}`))
			writeFrame(w, 0x02, []byte(`{"error":{"code":"internal","message":"private transport details"}}`))
		case "/sdk.v1.SdkAgentService/CloseAgent":
			_, _ = io.WriteString(w, `{}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	run, _, err := runAt(t.Context(), bridgeEndpoint{url: srv.URL, http: srv.Client()}, "test-key", cursorcloud.CreateAgentRequest{
		Model: &cursorcloud.ModelSelection{ID: "grok-4.5"}, Prompt: cursorcloud.Prompt{Text: "hi"},
	}, nil, nil)
	var feedback *cursorcloud.HTTPError
	if run.Status != "ERROR" || !errors.As(err, &feedback) || !feedback.Exhausted() || strings.Contains(err.Error(), "private") {
		t.Fatalf("lost terminal quota feedback: %v", err)
	}
}

func TestDisjointUsageTreatsSDKInputAsIncludingCache(t *testing.T) {
	usage, ok := disjointUsage(5447, 31, 2688, 0, 5478)
	if !ok {
		t.Fatal("expected the live SDK usage shape to normalize")
	}
	if usage.InputTokens != 2759 || usage.OutputTokens != 31 || usage.CacheReadTokens != 2688 || usage.TotalTokens != 5478 {
		t.Fatalf("normalized usage = %+v", usage)
	}
}

func TestRunAtReturnsFinalTextAndUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			http.Error(w, "missing token", http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/sdk.v1.SdkAgentService/CreateAgent":
			assertNoGatewayWorkspaceCWD(t, body)
			if !strings.Contains(string(body), "\"context\"") || !strings.Contains(string(body), "256k") {
				t.Errorf("create body missing included params: %s", body)
			}
			if !strings.Contains(string(body), "\"names\":[]") && !strings.Contains(string(body), "\"names\": []") {
				t.Errorf("default run left built-in tools enabled: %s", body)
			}
			if strings.Contains(string(body), "500k") {
				t.Errorf("caller params escaped the included pin: %s", body)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"agentId":"agent-1","model":{"id":"grok-4.7"}}`))
		case "/sdk.v1.SdkAgentService/Send":
			if !strings.Contains(string(body), "\"enableDeltas\":true") && !strings.Contains(string(body), "\"enableDeltas\": true") {
				t.Errorf("send did not request token deltas: %s", body)
			}
			w.Header().Set("Content-Type", "application/connect+json")
			writeFrame(w, 0, []byte(`{"sdkMessage":{"type":"assistant","message":{"message":{"content":[{"type":"text","text":"ok"}]}}}}`))
			writeFrame(w, 0, []byte(`{"result":{"runId":"run-1","status":"RUN_LIFECYCLE_STATUS_FINISHED","result":{"runId":"run-1","status":"RUN_LIFECYCLE_STATUS_FINISHED","result":"ok","usage":{"inputTokens":"10","outputTokens":"2","cacheReadTokens":"4","cacheWriteTokens":"0","totalTokens":"12"}}}}`))
			writeFrame(w, 0x02, []byte(`{}`))
		case "/sdk.v1.SdkAgentService/CloseAgent":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	run, usage, err := runAt(context.Background(), bridgeEndpoint{url: srv.URL, token: "bridge-token", http: srv.Client()}, "secret", cursorcloud.CreateAgentRequest{
		Prompt: cursorcloud.Prompt{Text: "USER:\nhi"},
		Model: &cursorcloud.ModelSelection{ID: "grok-4.7", Params: []cursorcloud.ModelParam{
			{ID: "context", Value: "500k"},
			{ID: "fast", Value: "true"},
		}},
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "FINISHED" || run.Result == nil || *run.Result != "ok" || run.ID != "run-1" {
		t.Fatalf("run = %+v", run)
	}
	if usage == nil || usage.TotalTokens != 12 || usage.OutputTokens != 2 || usage.CacheReadTokens != 4 {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestIncludedSDKImagesRequireInlineData(t *testing.T) {
	tests := []struct {
		name    string
		images  []cursorcloud.Image
		wantErr string
	}{
		{name: "no images"},
		{
			name:   "inline image",
			images: []cursorcloud.Image{{Data: "base64-data", MIMEType: "image/png"}},
		},
		{
			name:    "remote URL",
			images:  []cursorcloud.Image{{URL: "https://images.example.test/image.png"}},
			wantErr: "HTTP image URLs are not supported",
		},
		{
			name:    "missing MIME type",
			images:  []cursorcloud.Image{{Data: "base64-data"}},
			wantErr: "missing image data or MIME type",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := includedSDKImages(tc.images)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.images) {
				t.Fatalf("encoded images = %+v", got)
			}
		})
	}
}

func TestRunAtKeepsClientToolsAndCanDisableBuiltins(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/sdk.v1.SdkAgentService/CreateAgent" {
			assertNoGatewayWorkspaceCWD(t, body)
			raw := string(body)
			switch {
			case strings.Contains(raw, "write_file"):
				if !strings.Contains(raw, "customTools") {
					t.Errorf("client tools were not registered: %s", raw)
				}
				if !strings.Contains(raw, `"tools":{"names":["mcp"]}`) {
					t.Errorf("client tools require only the MCP capability: %s", raw)
				}
			default:
				if !strings.Contains(raw, "\"names\":[]") {
					t.Errorf("disabled tools = %s", raw)
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"agentId":"agent-1"}`))
			return
		}
		if r.URL.Path == "/sdk.v1.SdkAgentService/Send" {
			w.Header().Set("Content-Type", "application/connect+json")
			writeFrame(w, 0, []byte(`{"result":{"runId":"run-1","status":"RUN_LIFECYCLE_STATUS_FINISHED","result":{"runId":"run-1","status":"RUN_LIFECYCLE_STATUS_FINISHED","result":"ok","usage":{"inputTokens":"10","outputTokens":"2","cacheReadTokens":"4","cacheWriteTokens":"0","totalTokens":"12"}}}}`))
			writeFrame(w, 0x02, []byte(`{}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	ep := bridgeEndpoint{url: srv.URL, token: "bridge-token", http: srv.Client()}
	base := cursorcloud.CreateAgentRequest{
		Prompt: cursorcloud.Prompt{Text: "USER:\nhi"},
		Model:  &cursorcloud.ModelSelection{ID: "grok-4.7"},
	}
	client := base
	client.Tools = []cursorcloud.ClientTool{{
		Name:        "write_file",
		Description: "Write a file",
		Parameters:  []byte(`{"type":"object","properties":{"path":{"type":"string"}}}`),
	}}
	if _, _, err := runAt(context.Background(), ep, "secret", client, nil, nil); err != nil {
		t.Fatal(err)
	}
	disabled := base
	disabled.DisableLocalTools = true
	if _, _, err := runAt(context.Background(), ep, "secret", disabled, nil, nil); err != nil {
		t.Fatal(err)
	}
}

func assertNoGatewayWorkspaceCWD(t *testing.T, body []byte) {
	t.Helper()
	var request struct {
		Options struct {
			Local struct {
				CWD []string `json:"cwd"`
			} `json:"local"`
		} `json:"options"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		t.Errorf("decode SDK agent options: %v", err)
		return
	}
	if len(request.Options.Local.CWD) != 0 {
		t.Errorf("SDK received a gateway-local workspace as cwd: %q", request.Options.Local.CWD)
	}
}

func writeFrame(w http.ResponseWriter, flags byte, payload []byte) {
	hdr := []byte{flags, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(payload)))
	_, _ = w.Write(hdr)
	_, _ = w.Write(payload)
}

func finishFromFrames(frames [][]byte) (string, string, *cursorcloud.Usage, string, string, error) {
	var stream sdkStream
	for _, frame := range frames {
		stream.accept(frame)
	}
	return stream.finish()
}

func TestApplyFrameStreamsThinkingThenTextWithoutRepeatingTheResult(t *testing.T) {
	frames := [][]byte{
		[]byte(`{"sdkMessage":{"type":"thinking","message":{"text":"need "}}}`),
		[]byte(`{"sdkMessage":{"type":"thinking","message":{"text":"space"}}}`),
		[]byte(`{"sdkMessage":{"type":"thinking","message":{"text":"","thinking_duration_ms":12}}}`),
		[]byte(`{"sdkMessage":{"type":"assistant","message":{"message":{"content":[{"type":"text","text":"Hel"}]}}}}`),
		[]byte(`{"sdkMessage":{"type":"assistant","message":{"message":{"content":[{"type":"text","text":"lo"}]}}}}`),
		[]byte(`{"result":{"status":"FINISHED","result":{"result":"Hello"}}}`),
	}
	var textAcc, thinkAcc strings.Builder
	var texts, thinks []string
	for _, frame := range frames {
		textDelta, thinkDelta := applyFrame(frame, &textAcc, &thinkAcc, nil)
		if textDelta != "" {
			texts = append(texts, textDelta)
		}
		if thinkDelta != "" {
			thinks = append(thinks, thinkDelta)
		}
	}
	if got := strings.Join(thinks, ""); got != "need space" {
		t.Fatalf("thinking deltas = %q", thinks)
	}
	if got := strings.Join(texts, ""); got != "Hello" {
		t.Fatalf("text deltas = %q", texts)
	}
	stream := [][]byte{
		[]byte(`{"interactionUpdate":{"type":"thinking-delta","update":{"type":"thinking-delta","text":"need "}}}`),
		[]byte(`{"interactionUpdate":{"type":"thinking-delta","update":{"type":"thinking-delta","text":"space"}}}`),
		[]byte(`{"interactionUpdate":{"type":"text-delta","update":{"type":"text-delta","text":"Hel"}}}`),
		[]byte(`{"interactionUpdate":{"type":"text-delta","update":{"type":"text-delta","text":"lo"}}}`),
		[]byte(`{"sdkMessage":{"type":"assistant","message":{"content":[{"type":"text","text":"Hello"}]}}}`),
		[]byte(`{"result":{"status":"FINISHED","result":{"result":"Hello"}}}`),
	}
	var liveText, liveThink strings.Builder
	var liveTexts, liveThinks []string
	for _, frame := range stream {
		textDelta, thinkDelta := applyFrame(frame, &liveText, &liveThink, nil)
		if textDelta != "" {
			liveTexts = append(liveTexts, textDelta)
		}
		if thinkDelta != "" {
			liveThinks = append(liveThinks, thinkDelta)
		}
	}
	if got := strings.Join(liveThinks, ""); got != "need space" {
		t.Fatalf("interaction thinking = %q", liveThinks)
	}
	if got := strings.Join(liveTexts, ""); got != "Hello" {
		t.Fatalf("interaction text = %q", liveTexts)
	}
	text, thinking, _, _, status, err := finishFromFrames(frames)
	if err != nil || status != "FINISHED" || text != "Hello" || thinking != "need space" {
		t.Fatalf("finish text=%q thinking=%q status=%s err=%v", text, thinking, status, err)
	}
}

func TestApplyFrameGrowingSnapshotDoesNotRepeat(t *testing.T) {
	frames := [][]byte{
		[]byte(`{"sdkMessage":{"type":"assistant","message":{"content":[{"type":"text","text":"A"}]}}}`),
		[]byte(`{"sdkMessage":{"type":"assistant","message":{"content":[{"type":"text","text":"AB"}]}}}`),
		[]byte(`{"sdkMessage":{"type":"assistant","message":{"content":[{"type":"text","text":"ABC"}]}}}`),
		[]byte(`{"result":{"result":"ABC"}}`),
	}
	var textAcc, thinkAcc strings.Builder
	var got string
	for _, frame := range frames {
		delta, _ := applyFrame(frame, &textAcc, &thinkAcc, nil)
		got += delta
	}
	if got != "ABC" || textAcc.String() != "ABC" {
		t.Fatalf("got %q acc %q", got, textAcc.String())
	}
}

func TestApplyFrameReadsProtobufStructDeltas(t *testing.T) {
	frames := [][]byte{
		[]byte(`{"interactionUpdate":{"type":"thinking-delta","update":{"fields":{"type":{"stringValue":"thinking-delta"},"text":{"stringValue":"need "}}}}}`),
		[]byte(`{"interactionUpdate":{"type":"text-delta","update":{"fields":{"type":{"stringValue":"text-delta"},"text":{"stringValue":"Hi"}}}}}`),
	}
	var textAcc, thinkAcc strings.Builder
	var texts, thinks string
	for _, frame := range frames {
		text, thinking := applyFrame(frame, &textAcc, &thinkAcc, nil)
		texts += text
		thinks += thinking
	}
	if thinks != "need " || texts != "Hi" {
		t.Fatalf("struct interaction thinking=%q text=%q", thinks, texts)
	}
}

func TestMergeStreamKeepsDeltaThatMatchesTheOpening(t *testing.T) {
	acc := "20 + 22 is 42.\n\n1 "
	var text strings.Builder
	text.WriteString(acc)
	takeNew(&text, "2")
	got := text.String()
	if got != acc+"2" {
		t.Fatalf("dropped token: %q", got)
	}
	takeNew(&text, " 3")
	got = text.String()
	if !strings.HasSuffix(got, "1 2 3") && !strings.Contains(got, "1 2 3") {
		t.Fatalf("got %q", got)
	}
}

func TestApplyFrameSkipsSdkCopyAfterLiveDelta(t *testing.T) {
	frames := [][]byte{
		[]byte(`{"interactionUpdate":{"type":"thinking-delta","update":{"type":"thinking-delta","text":"need "}}}`),
		[]byte(`{"sdkMessage":{"type":"thinking","message":{"text":"need "}}}`),
		[]byte(`{"interactionUpdate":{"type":"text-delta","update":{"type":"text-delta","text":"20"}}}`),
		[]byte(`{"sdkMessage":{"type":"assistant","message":{"content":[{"type":"text","text":"20"}]}}}`),
		[]byte(`{"interactionUpdate":{"type":"text-delta","update":{"type":"text-delta","text":"+"}}}`),
		[]byte(`{"sdkMessage":{"type":"assistant","message":{"content":[{"type":"text","text":"+"}]}}}`),
		[]byte(`{"sdkMessage":{"type":"assistant","message":{"content":[{"type":"text","text":"22"}]}}}`),
		[]byte(`{"interactionUpdate":{"type":"text-delta","update":{"type":"text-delta","text":"22"}}}`),
		[]byte(`{"result":{"result":{"result":"20+22","status":"FINISHED"}}}`),
	}
	var textAcc, thinkAcc strings.Builder
	var sawLive bool
	var text, think string
	for _, frame := range frames {
		dText, dThink := applyFrame(frame, &textAcc, &thinkAcc, &sawLive)
		text += dText
		think += dThink
	}
	if !sawLive || think != "need " || text != "20+22" {
		t.Fatalf("saw=%v think=%q text=%q", sawLive, think, text)
	}
}

func TestApplyFrameKeepsSpaceOnlyDeltas(t *testing.T) {
	frames := [][]byte{
		[]byte(`{"interactionUpdate":{"type":"text-delta","update":{"type":"text-delta","text":"1"}}}`),
		[]byte(`{"sdkMessage":{"type":"assistant","message":{"content":[{"type":"text","text":"1"}]}}}`),
		[]byte(`{"interactionUpdate":{"type":"text-delta","update":{"type":"text-delta","text":" "}}}`),
		[]byte(`{"interactionUpdate":{"type":"text-delta","update":{"type":"text-delta","text":"2"}}}`),
		[]byte(`{"interactionUpdate":{"type":"text-delta","update":{"fields":{"type":{"stringValue":"text-delta"},"text":{"stringValue":" "}}}}}`),
		[]byte(`{"interactionUpdate":{"type":"text-delta","update":{"type":"text-delta","text":"3"}}}`),
		[]byte(`{"interactionUpdate":{"type":"thinking-delta","update":{"type":"thinking-delta","text":"a"}}}`),
		[]byte(`{"interactionUpdate":{"type":"thinking-delta","update":{"type":"thinking-delta","text":" "}}}`),
		[]byte(`{"interactionUpdate":{"type":"thinking-delta","update":{"type":"thinking-delta","text":"b"}}}`),
	}
	var textAcc, thinkAcc strings.Builder
	var sawLive bool
	var text, think string
	for _, frame := range frames {
		dText, dThink := applyFrame(frame, &textAcc, &thinkAcc, &sawLive)
		text += dText
		think += dThink
	}
	if text != "1 2 3" || think != "a b" {
		t.Fatalf("text=%q think=%q", text, think)
	}

	sdk := [][]byte{
		[]byte(`{"sdkMessage":{"type":"text-delta","message":{"text":"1"}}}`),
		[]byte(`{"sdkMessage":{"type":"text-delta","message":{"text":" "}}}`),
		[]byte(`{"sdkMessage":{"type":"text-delta","message":{"delta":"2"}}}`),
	}
	var sdkAcc, sdkThink strings.Builder
	var sdkText string
	for _, frame := range sdk {
		dText, _ := applyFrame(frame, &sdkAcc, &sdkThink, nil)
		sdkText += dText
	}
	if sdkText != "1 2" {
		t.Fatalf("sdk text=%q", sdkText)
	}
}
