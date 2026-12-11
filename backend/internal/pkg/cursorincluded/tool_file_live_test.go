//go:build cursor_live

package cursorincluded

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

func TestIncludedLiveToolFiles(t *testing.T) {
	key := liveAPIKey(t)
	_ = os.Setenv("CURSOR_INCLUDED_DEBUG", "1")
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()

	t.Run("two_client_writes", func(t *testing.T) {
		callCtx, cancel := context.WithTimeout(ctx, 8*time.Minute)
		defer cancel()
		prompt := "Create two files by calling write_file once per file. These calls do not depend on each other, so make both calls before you stop. First: path a.txt and contents AAA-FILE. Second: path b.txt and contents BBB-FILE."
		body, err := json.Marshal(map[string]any{
			"model": "grok-4.7",
			"messages": []map[string]string{{"role": "user", "content": prompt}},
			"tools": []map[string]any{{
				"type": "function",
				"function": map[string]any{
					"name": "write_file",
					"description": "Write a UTF-8 text file. The API client executes this function after you call it.",
					"parameters": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"path": map[string]string{"type": "string"},
							"contents": map[string]string{"type": "string"},
						},
						"required": []string{"path", "contents"},
					},
				},
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		text, calls, usage, err := askRun(callCtx, key, body, false)
		scenarioLog("two_writes err=%v calls=%s text=%q %s", err, previewCalls(calls), preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, call := range calls {
			if call.Name != "write_file" {
				continue
			}
			got[filepath.Base(gjson.Get(call.Arguments, "path").String())] = gjson.Get(call.Arguments, "contents").String()
		}
		if got["a.txt"] != "AAA-FILE" || got["b.txt"] != "BBB-FILE" {
			t.Fatalf("writes = %+v calls=%s", got, previewCalls(calls))
		}
		toolCalls := make([]map[string]any, 0, len(calls))
		for _, call := range calls {
			toolCalls = append(toolCalls, map[string]any{
				"id": call.ID, "type": "function",
				"function": map[string]string{"name": call.Name, "arguments": call.Arguments},
			})
		}
		messages := []map[string]any{
			{"role": "user", "content": prompt},
			{"role": "assistant", "content": nil, "tool_calls": toolCalls},
		}
		for _, call := range calls {
			messages = append(messages, map[string]any{"role": "tool", "tool_call_id": call.ID, "content": "wrote " + call.Name})
		}
		messages = append(messages, map[string]any{"role": "user", "content": "Reply with only AAA-FILE,BBB-FILE"})
		follow, err := json.Marshal(map[string]any{"model": "grok-4.7", "tool_choice": "none", "messages": messages})
		if err != nil {
			t.Fatal(err)
		}
		text, calls, usage, err = askRun(callCtx, key, follow, false)
		scenarioLog("two_writes_follow err=%v calls=%d text=%q %s", err, len(calls), preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 0 || !strings.Contains(text, "AAA-FILE") || !strings.Contains(text, "BBB-FILE") {
			t.Fatalf("follow text=%q calls=%d", text, len(calls))
		}
	})

	t.Run("responses_patch", func(t *testing.T) {
		callCtx, cancel := context.WithTimeout(ctx, 8*time.Minute)
		defer cancel()
		body := []byte(`{"model":"grok-4.7","input":"Use the apply_patch tool to create hello.txt. The tool input must include the exact marker PATCH-FILE-OK. Call it once.","tools":[{"type":"custom","name":"apply_patch","description":"Write a file for the API client. Put the entire tool input in the input string."}]}`)
		text, calls, usage, err := askRun(callCtx, key, body, true)
		scenarioLog("responses_patch err=%v calls=%s text=%q %s", err, previewCalls(calls), preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 1 || calls[0].Name != "apply_patch" || !strings.Contains(calls[0].Arguments, "PATCH-FILE-OK") {
			t.Fatalf("patch calls = %+v text=%q", calls, text)
		}
	})

	t.Run("client_shell", func(t *testing.T) {
		callCtx, cancel := context.WithTimeout(ctx, 8*time.Minute)
		defer cancel()
		body := []byte(`{"model":"grok-4.7","messages":[{"role":"user","content":"Call the shell function once. The command argument must be exactly echo SHELL-CALL-OK. Then stop."}],"tools":[{"type":"function","function":{"name":"shell","description":"Run a command. The API client executes it.","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}}]}`)
		text, calls, usage, err := askRun(callCtx, key, body, false)
		scenarioLog("client_shell err=%v calls=%s text=%q %s", err, previewCalls(calls), preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 1 || calls[0].Name != "shell" || !strings.Contains(calls[0].Arguments, "SHELL-CALL-OK") {
			t.Fatalf("shell calls = %+v text=%q", calls, text)
		}
	})

	t.Run("builtin_shell_file", func(t *testing.T) {
		callCtx, cancel := context.WithTimeout(ctx, 8*time.Minute)
		defer cancel()
		dir, err := WorkspaceForKey(key)
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(dir, "shell-out.txt"))
		first := "Use the shell to write a file named shell-out.txt in the current working directory. The file contents must be exactly shell-file-ok and nothing else. After the command finishes, reply with only SHELL-WROTE."
		text, usage, err := askGrok(callCtx, key, []map[string]string{{"role": "user", "content": first}})
		path := findNamed(dir, "shell-out.txt")
		contents := ""
		if path != "" {
			raw, readErr := os.ReadFile(path)
			contents = strings.TrimSpace(string(raw))
			if readErr != nil {
				contents = "read error: " + readErr.Error()
			}
		}
		scenarioLog("builtin_shell err=%v file=%q contents=%q text=%q %s", err, path, contents, preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if contents != "shell-file-ok" {
			t.Fatalf("shell-out.txt = %q path %q reply %q", contents, path, text)
		}
		text, usage, err = askGrok(callCtx, key, []map[string]string{
			{"role": "user", "content": first},
			{"role": "assistant", "content": text},
			{"role": "user", "content": "Read shell-out.txt and reply with only its exact contents."},
		})
		scenarioLog("builtin_shell_read err=%v text=%q %s", err, preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(text, "shell-file-ok") {
			t.Fatalf("readback = %q", text)
		}
	})
}

func TestIncludedNativeShellAndPatch(t *testing.T) {
	key := liveAPIKey(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	t.Run("responses_native_patch", func(t *testing.T) {
		callCtx, stop := context.WithTimeout(ctx, 8*time.Minute)
		defer stop()
		body := []byte(`{"model":"grok-4.7","input":"Call the apply_patch tool exactly once. Its input must include the marker NATIVE-PATCH-OK. Do not call the shell. Then stop.","tools":[{"type":"local_shell"},{"type":"shell"},{"type":"apply_patch"}]}`)
		text, calls, usage, err := askRun(callCtx, key, body, true)
		scenarioLog("native_patch err=%v calls=%s text=%q %s", err, previewCalls(calls), preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 1 || calls[0].Name != "apply_patch" || !strings.Contains(calls[0].Arguments, "NATIVE-PATCH-OK") {
			t.Fatalf("native patch = %s text=%q", previewCalls(calls), text)
		}
		follow, err := json.Marshal(map[string]any{
			"model":       "grok-4.7",
			"tool_choice": "none",
			"input": []any{
				map[string]string{"role": "user", "content": "Call the apply_patch tool exactly once. Its input must include the marker NATIVE-PATCH-OK. Do not call the shell. Then stop."},
				map[string]any{"type": "apply_patch_call", "call_id": calls[0].ID, "name": "apply_patch", "input": calls[0].Arguments},
				map[string]any{"type": "apply_patch_call_output", "call_id": calls[0].ID, "output": "applied NATIVE-PATCH-OK"},
				map[string]string{"role": "user", "content": "Reply with only the word applied."},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		text, calls, usage, err = askRun(callCtx, key, follow, true)
		scenarioLog("native_patch_follow err=%v calls=%d text=%q %s", err, len(calls), preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 0 || !strings.EqualFold(strings.TrimSpace(text), "applied") {
			t.Fatalf("patch follow text=%q calls=%d", text, len(calls))
		}
	})

	t.Run("chat_native_shell_then_result", func(t *testing.T) {
		callCtx, stop := context.WithTimeout(ctx, 8*time.Minute)
		defer stop()
		body := []byte(`{"model":"grok-4.7","messages":[{"role":"user","content":"Call local_shell exactly once. The command must be exactly echo NATIVE-SHELL-OK. Do not call any other tool. Then stop."}],"tools":[{"type":"local_shell"},{"type":"apply_patch"}]}`)
		text, calls, usage, err := askRun(callCtx, key, body, false)
		scenarioLog("native_shell err=%v calls=%s text=%q %s", err, previewCalls(calls), preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 1 || calls[0].Name != "local_shell" || !strings.Contains(calls[0].Arguments, "NATIVE-SHELL-OK") {
			t.Fatalf("native shell = %s text=%q", previewCalls(calls), text)
		}
		if !strings.Contains(calls[0].Arguments, `"command"`) {
			t.Fatalf("shell arguments = %s", calls[0].Arguments)
		}
		follow, err := json.Marshal(map[string]any{
			"model":       "grok-4.7",
			"tool_choice": "none",
			"messages": []map[string]any{
				{"role": "user", "content": "Call local_shell exactly once. The command must be exactly echo NATIVE-SHELL-OK. Do not call any other tool. Then stop."},
				{"role": "assistant", "content": nil, "tool_calls": []map[string]any{{
					"id": calls[0].ID, "type": "function",
					"function": map[string]string{"name": calls[0].Name, "arguments": calls[0].Arguments},
				}}},
				{"role": "tool", "tool_call_id": calls[0].ID, "content": "NATIVE-SHELL-OK"},
				{"role": "user", "content": "Reply with only NATIVE-SHELL-OK"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		text, calls, usage, err = askRun(callCtx, key, follow, false)
		scenarioLog("native_shell_follow err=%v calls=%d text=%q %s", err, len(calls), preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 0 || !strings.Contains(text, "NATIVE-SHELL-OK") {
			t.Fatalf("shell follow text=%q calls=%d", text, len(calls))
		}
	})
}
