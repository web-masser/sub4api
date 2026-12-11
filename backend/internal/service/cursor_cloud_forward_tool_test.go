package service

import (
	"encoding/json"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/apicompat"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
)

func TestCursorCompletionReturnsToolCalls(t *testing.T) {
	text := "ignore me"
	reply := cursorCompletion("chatcmpl-1", 10, "grok-4.7", cursorcloud.Run{
		Result: &text,
		ToolCalls: []cursorcloud.ToolCall{{
			ID: "call_1", Name: "write_file", Arguments: `{"path":"note.txt","contents":"client-write-ok"}`,
		}},
	}, nil)
	if reply.Choices[0].FinishReason != "tool_calls" {
		t.Fatalf("finish = %s", reply.Choices[0].FinishReason)
	}
	if string(reply.Choices[0].Message.Content) != "null" {
		t.Fatalf("content = %s", reply.Choices[0].Message.Content)
	}
	if len(reply.Choices[0].Message.ToolCalls) != 1 || reply.Choices[0].Message.ToolCalls[0].Function.Name != "write_file" {
		t.Fatalf("calls = %+v", reply.Choices[0].Message.ToolCalls)
	}
	responses := apicompat.ChatCompletionsResponseToResponses(reply, "grok-4.7", nil, nil, false, nil)
	raw, _ := json.Marshal(responses)
	if !json.Valid(raw) || !contains(string(raw), "function_call") || !contains(string(raw), "write_file") {
		t.Fatalf("responses = %s", raw)
	}
	custom := apicompat.ChatCompletionsResponseToResponses(reply, "grok-4.7", map[string]bool{"write_file": true}, nil, false, nil)
	raw, _ = json.Marshal(custom)
	if !contains(string(raw), "custom_tool_call") || !contains(string(raw), "client-write-ok") {
		t.Fatalf("custom responses = %s", raw)
	}
}

func TestCursorNamespaceToolsCopiesIncludedNames(t *testing.T) {
	got := cursorNamespaceTools(map[string]cursorcloud.ToolNamespace{
		"files__read_file": {Namespace: "files", Name: "read_file"},
	})
	if got["files__read_file"].Namespace != "files" || got["files__read_file"].Name != "read_file" {
		t.Fatalf("namespace tools = %+v", got)
	}
}

func contains(s, part string) bool {
	return len(s) >= len(part) && (s == part || len(part) == 0 || indexOf(s, part) >= 0)
}

func indexOf(s, part string) int {
	for i := 0; i+len(part) <= len(s); i++ {
		if s[i:i+len(part)] == part {
			return i
		}
	}
	return -1
}
