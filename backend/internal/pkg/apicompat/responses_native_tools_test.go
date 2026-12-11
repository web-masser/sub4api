package apicompat

import (
	"strings"
	"testing"
)

func TestNativeResponsesCallShapes(t *testing.T) {
	shell, ok := NativeResponsesCall("local_shell", "call_s", "item_s", `{"command":"echo NATIVE-SHELL-OK"}`)
	if !ok {
		t.Fatal("local_shell not recognized")
	}
	raw := string(mustMarshalOutput(t, shell))
	if !strings.Contains(raw, `"type":"local_shell_call"`) || !strings.Contains(raw, `"type":"exec"`) || !strings.Contains(raw, `"echo"`) || !strings.Contains(raw, `"NATIVE-SHELL-OK"`) {
		t.Fatalf("local shell = %s", raw)
	}
	if strings.Contains(raw, `"function_call"`) {
		t.Fatalf("local shell fell back to function_call: %s", raw)
	}

	argv, ok := NativeResponsesCall("local_shell", "call_a", "item_a", `{"command":["bash","-lc","echo KEEP"],"working_directory":"src"}`)
	if !ok {
		t.Fatal("argv shell not recognized")
	}
	raw = string(mustMarshalOutput(t, argv))
	if !strings.Contains(raw, `"bash"`) || !strings.Contains(raw, `"-lc"`) || !strings.Contains(raw, `"working_directory":"src"`) {
		t.Fatalf("argv shell = %s", raw)
	}

	sh, ok := NativeResponsesCall("shell", "call_h", "item_h", `{"commands":["echo SHELL-OK"]}`)
	if !ok {
		t.Fatal("shell not recognized")
	}
	raw = string(mustMarshalOutput(t, sh))
	if !strings.Contains(raw, `"type":"shell_call"`) || !strings.Contains(raw, `"echo SHELL-OK"`) || !strings.Contains(raw, `"timeout_ms":null`) {
		t.Fatalf("shell = %s", raw)
	}

	patch, ok := NativeResponsesCall("apply_patch", "call_p", "item_p", `{"operation_type":"create_file","path":"note.txt","diff":"+NATIVE-PATCH-OK\n"}`)
	if !ok {
		t.Fatal("patch not recognized")
	}
	raw = string(mustMarshalOutput(t, patch))
	if !strings.Contains(raw, `"type":"apply_patch_call"`) || !strings.Contains(raw, `"create_file"`) || !strings.Contains(raw, `"note.txt"`) || !strings.Contains(raw, `NATIVE-PATCH-OK`) {
		t.Fatalf("patch = %s", raw)
	}
	if strings.Contains(raw, `"custom_tool_call"`) || strings.Contains(raw, `"function_call"`) {
		t.Fatalf("patch used the wrong item type: %s", raw)
	}

	fromText, ok := NativeResponsesCall("apply_patch", "call_t", "item_t", `{"input":"*** Begin Patch\n*** Add File: hello.txt\n+hi\n*** End Patch"}`)
	if !ok {
		t.Fatal("text patch not recognized")
	}
	raw = string(mustMarshalOutput(t, fromText))
	if !strings.Contains(raw, `"path":"hello.txt"`) || !strings.Contains(raw, `"create_file"`) || !strings.Contains(raw, "+hi") {
		t.Fatalf("text patch = %s", raw)
	}
}

func TestNativeResponsesStreamUsesShellCall(t *testing.T) {
	state := NewChatCompletionsToResponsesStreamState("grok-4.7")
	state.NativeTools = map[string]string{"local_shell": "local_shell", "apply_patch": "apply_patch"}
	index := 0
	finish := "tool_calls"
	events := ChatCompletionsChunkToResponsesEvents(&ChatCompletionsChunk{
		Choices: []ChatChunkChoice{{
			Delta: ChatDelta{ToolCalls: []ChatToolCall{{
				Index: &index,
				ID:    "call_s",
				Type:  "function",
				Function: ChatFunctionCall{
					Name:      "local_shell",
					Arguments: `{"command":"echo STREAM-SHELL-OK"}`,
				},
			}}},
			FinishReason: &finish,
		}},
	}, state)
	events = append(events, FinalizeChatCompletionsResponsesStream(state)...)
	joined := marshalEvents(t, events)
	if strings.Contains(joined, `"type":"function_call"`) {
		t.Fatalf("stream used function_call: %s", joined)
	}
	if !strings.Contains(joined, `"type":"local_shell_call"`) || !strings.Contains(joined, "STREAM-SHELL-OK") || !strings.Contains(joined, `"type":"exec"`) {
		t.Fatalf("stream = %s", joined)
	}
}

func mustMarshalOutput(t *testing.T, item ResponsesOutput) []byte {
	t.Helper()
	raw, err := item.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func marshalEvents(t *testing.T, events []ResponsesStreamEvent) string {
	t.Helper()
	var b strings.Builder
	for _, event := range events {
		raw, err := event.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		b.Write(raw)
		b.WriteByte('\n')
	}
	return b.String()
}
