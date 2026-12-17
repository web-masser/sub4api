package cursorincluded

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestToolCallbackPreservesLongUTF8WriteArguments(t *testing.T) {
	const agentID = "agent-utf8-roundtrip-test"
	const callbackToken = "test-callback-token"
	contents := strings.Repeat("山川、鹈鹕🪶：远方的田野与小路。\n", 1400) + "<!-- tail: UTF8-7c31 -->\n"
	if !utf8.ValidString(contents) || len([]rune(contents)) < 8000 {
		t.Fatalf("test payload must be valid UTF-8 and exceed 8000 characters")
	}
	arguments, err := json.Marshal(struct {
		Path     string `json:"path"`
		Contents string `json:"contents"`
	}{Path: "/Users/meng/Desktop/测试6688999559.html", Contents: contents})
	if err != nil {
		t.Fatal(err)
	}
	callbackBody, err := json.Marshal(struct {
		AgentID string          `json:"agentId"`
		Name    string          `json:"toolName"`
		Args    json.RawMessage `json:"args"`
	}{AgentID: agentID, Name: "write_file", Args: arguments})
	if err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := &toolRun{
		ctx:     runCtx,
		events:  make(chan turnEvent, 1),
		allowed: map[string]bool{"write_file": true},
	}
	activeAgents.Store(agentID, run)
	defer activeAgents.Delete(agentID)

	req := httptest.NewRequest(http.MethodPost, "/sdk.v1.SdkCustomToolCallbackService/CallCustomTool", strings.NewReader(string(callbackBody)))
	req.Header.Set("Authorization", "Bearer "+callbackToken)
	recorder := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		callbackHandler(callbackToken).ServeHTTP(recorder, req)
		close(done)
	}()

	var event turnEvent
	select {
	case event = <-run.events:
	case <-done:
		t.Fatalf("callback returned before publishing tool call: HTTP %d body=%s", recorder.Code, recorder.Body.String())
	}
	if event.call == nil || event.call.wire.Name != "write_file" {
		t.Fatalf("callback event = %+v", event)
	}
	if event.call.wire.Arguments != string(arguments) {
		t.Fatalf("callback changed tool arguments: got=%d bytes want=%d bytes", len(event.call.wire.Arguments), len(arguments))
	}
	var got struct {
		Path     string `json:"path"`
		Contents string `json:"contents"`
	}
	if err := json.Unmarshal([]byte(event.call.wire.Arguments), &got); err != nil {
		t.Fatal(err)
	}
	if got.Path != "/Users/meng/Desktop/测试6688999559.html" || got.Contents != contents {
		t.Fatalf("callback changed path/content: path=%q bytes=%d want_bytes=%d", got.Path, len(got.Contents), len(contents))
	}

	event.call.reply <- "saved"
	<-done
	if recorder.Code != http.StatusOK {
		t.Fatalf("callback status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var response struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Result.Content) != 1 || response.Result.Content[0].Text != "saved" {
		t.Fatalf("callback result = %+v", response.Result)
	}
}
