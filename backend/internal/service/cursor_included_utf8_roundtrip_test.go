package service

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/MACOS-DO/sub4api/internal/pkg/apicompat"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// A local regression test for the gateway boundary only: the included SDK
// produces a write_file call, then this gateway serializes it for Chat
// Completions or Responses clients. The client itself performs the disk write.
func TestCursorIncludedWriteFilePreservesLongUTF8Contents(t *testing.T) {
	seed, err := os.ReadFile("testdata/cursor_included_editor_zh.html")
	if err != nil {
		t.Fatal(err)
	}
	contents := strings.Repeat(string(seed), 128) + "<!-- exact-tail: 鹈鹕🪶-7c31 -->\n"
	if !utf8.ValidString(contents) || len([]rune(contents)) < 8000 {
		t.Fatalf("test payload must be valid UTF-8 and exceed 8000 characters: bytes=%d", len(contents))
	}

	const target = "/Users/meng/Desktop/测试6688999559.html"
	args, err := json.Marshal(struct {
		Path     string `json:"path"`
		Contents string `json:"contents"`
	}{Path: target, Contents: contents})
	if err != nil {
		t.Fatal(err)
	}
	call := cursorcloud.ToolCall{
		ID:        "call_ci_utf8_roundtrip",
		Name:      "write_file",
		Arguments: string(args),
	}
	run := cursorcloud.Run{ToolCalls: []cursorcloud.ToolCall{call}}
	chat := cursorCompletion("chatcmpl-utf8", 1, "grok-4.7", run, nil)

	chatRaw, err := json.Marshal(chat)
	if err != nil {
		t.Fatal(err)
	}
	assertUTF8WriteArgs(t, chatRaw, "choices.0.message.tool_calls.0.function.arguments", target, contents)

	responses := apicompat.ChatCompletionsResponseToResponsesNative(chat, "grok-4.7", nil, nil, false, nil, nil)
	responsesRaw, err := json.Marshal(responses)
	if err != nil {
		t.Fatal(err)
	}
	assertUTF8WriteArgs(t, responsesRaw, "output.0.arguments", target, contents)

	gin.SetMode(gin.TestMode)
	index := 0
	finish := "tool_calls"
	delta := apicompat.ChatDelta{ToolCalls: []apicompat.ChatToolCall{{
		Index: &index,
		ID:    call.ID,
		Type:  "function",
		Function: apicompat.ChatFunctionCall{
			Name:      call.Name,
			Arguments: call.Arguments,
		},
	}}}

	chatRecorder := httptest.NewRecorder()
	chatCtx, _ := gin.CreateTestContext(chatRecorder)
	chatOutput := newCursorOutput(chatCtx, "grok-4.7", false, time.Unix(1, 0))
	if err := chatOutput.chunk(delta, &finish, nil); err != nil {
		t.Fatal(err)
	}
	assertUTF8SSEWriteArgs(t, chatRecorder.Body.Bytes(), "choices.0.delta.tool_calls.0.function.arguments", target, contents)

	responsesRecorder := httptest.NewRecorder()
	responsesCtx, _ := gin.CreateTestContext(responsesRecorder)
	responsesOutput := newCursorOutput(responsesCtx, "grok-4.7", true, time.Unix(1, 0))
	if err := responsesOutput.chunk(delta, &finish, nil); err != nil {
		t.Fatal(err)
	}
	if err := responsesOutput.events(apicompat.FinalizeChatCompletionsResponsesStream(responsesOutput.state)); err != nil {
		t.Fatal(err)
	}
	assertUTF8ResponsesSSEWriteArgs(t, responsesRecorder.Body.Bytes(), target, contents)

	// Simulate the final client-side UTF-8 write into a Chinese-named path.
	// This checks byte-for-byte file contents, but is not a substitute for
	// exercising Cursor's own editor/tool implementation on the customer's PC.
	var decoded struct {
		Path     string `json:"path"`
		Contents string `json:"contents"`
	}
	if err := json.Unmarshal(args, &decoded); err != nil {
		t.Fatal(err)
	}
	diskPath := t.TempDir() + string(os.PathSeparator) + "测试6688999559.html"
	if err := os.WriteFile(diskPath, []byte(decoded.Contents), 0600); err != nil {
		t.Fatal(err)
	}
	onDisk, err := os.ReadFile(diskPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(onDisk, []byte(contents)) {
		t.Fatalf("simulated client write changed bytes: got=%d want=%d", len(onDisk), len(contents))
	}
}

func assertUTF8WriteArgs(t *testing.T, raw []byte, selector, wantPath, wantContents string) {
	t.Helper()
	arguments := gjson.GetBytes(raw, selector).String()
	if !json.Valid([]byte(arguments)) {
		t.Fatalf("%s is not complete JSON (argument bytes=%d)", selector, len(arguments))
	}
	var got struct {
		Path     string `json:"path"`
		Contents string `json:"contents"`
	}
	if err := json.Unmarshal([]byte(arguments), &got); err != nil {
		t.Fatalf("decode %s: %v", selector, err)
	}
	if got.Path != wantPath || got.Contents != wantContents {
		t.Fatalf("%s did not preserve path/content: path=%q bytes=%d want_bytes=%d tail=%q", selector, got.Path, len(got.Contents), len(wantContents), tailUTF8(got.Contents, 80))
	}
}

func assertUTF8SSEWriteArgs(t *testing.T, raw []byte, selector, wantPath, wantContents string) {
	t.Helper()
	found := false
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 4096), 2<<20)
	for scanner.Scan() {
		data, ok := strings.CutPrefix(scanner.Text(), "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		if gjson.Get(data, selector).Exists() {
			assertUTF8WriteArgs(t, []byte(data), selector, wantPath, wantContents)
			found = true
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatalf("SSE did not contain %s; response bytes=%d", selector, len(raw))
	}
}

func assertUTF8ResponsesSSEWriteArgs(t *testing.T, raw []byte, wantPath, wantContents string) {
	t.Helper()
	found := false
	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 4096), 2<<20)
	for scanner.Scan() {
		data, ok := strings.CutPrefix(scanner.Text(), "data: ")
		if !ok || data == "[DONE]" {
			continue
		}
		eventType := gjson.Get(data, "type").String()
		switch eventType {
		case "response.function_call_arguments.done":
			assertUTF8WriteArgs(t, []byte(`{"arguments":`+mustJSONQuote(t, gjson.Get(data, "arguments").String())+`}`), "arguments", wantPath, wantContents)
			found = true
		case "response.output_item.done":
			if gjson.Get(data, "item.type").String() == "function_call" {
				assertUTF8WriteArgs(t, []byte(`{"arguments":`+mustJSONQuote(t, gjson.Get(data, "item.arguments").String())+`}`), "arguments", wantPath, wantContents)
				found = true
			}
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatalf("Responses SSE did not contain a completed function call; response bytes=%d", len(raw))
	}
}

func mustJSONQuote(t *testing.T, s string) string {
	t.Helper()
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func tailUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}
