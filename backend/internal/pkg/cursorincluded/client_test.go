package cursorincluded

import (
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
)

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

func TestRunAtKeepsClientToolsAndCanDisableBuiltins(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/sdk.v1.SdkAgentService/CreateAgent" {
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

func writeFrame(w http.ResponseWriter, flags byte, payload []byte) {
	hdr := []byte{flags, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(payload)))
	_, _ = w.Write(hdr)
	_, _ = w.Write(payload)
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
	var textAcc, thinkAcc string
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
	var liveText, liveThink string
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
	var textAcc, thinkAcc string
	var got string
	for _, frame := range frames {
		delta, _ := applyFrame(frame, &textAcc, &thinkAcc, nil)
		got += delta
	}
	if got != "ABC" || textAcc != "ABC" {
		t.Fatalf("got %q acc %q", got, textAcc)
	}
}

func TestApplyFrameReadsProtobufStructDeltas(t *testing.T) {
	frames := [][]byte{
		[]byte(`{"interactionUpdate":{"type":"thinking-delta","update":{"fields":{"type":{"stringValue":"thinking-delta"},"text":{"stringValue":"need "}}}}}`),
		[]byte(`{"interactionUpdate":{"type":"text-delta","update":{"fields":{"type":{"stringValue":"text-delta"},"text":{"stringValue":"Hi"}}}}}`),
	}
	var textAcc, thinkAcc, texts, thinks string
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
	got := mergeStream(acc, "2")
	if got != acc+"2" {
		t.Fatalf("dropped token: %q", got)
	}
	got = mergeStream(got, " 3")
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
	var textAcc, thinkAcc string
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
	var textAcc, thinkAcc string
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
	var sdkAcc, sdkThink string
	var sdkText string
	for _, frame := range sdk {
		dText, _ := applyFrame(frame, &sdkAcc, &sdkThink, nil)
		sdkText += dText
	}
	if sdkText != "1 2" {
		t.Fatalf("sdk text=%q", sdkText)
	}
}
