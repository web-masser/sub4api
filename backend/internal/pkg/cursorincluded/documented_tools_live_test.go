//go:build cursor_live

package cursorincluded

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
)

// TestIncludedDocumentedClientTools checks the tool ids from the agent docs:
// write, search_replace, read_file, and run_terminal_cmd. The client must
// receive the call, and a file tool must not write the gateway workspace.
func TestIncludedDocumentedClientTools(t *testing.T) {
	key := liveAPIKey(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	t.Run("text", func(t *testing.T) {
		callCtx, stop := context.WithTimeout(ctx, 4*time.Minute)
		defer stop()
		text, usage, err := askResponses(callCtx, key, "Reply with the single word pong.")
		scenarioLog("doc text err=%v text=%q %s", err, preview(text), usageLine(usage))
		if err != nil || !strings.Contains(strings.ToLower(text), "pong") {
			t.Fatalf("text = %q err=%v", text, err)
		}
	})

	t.Run("write", func(t *testing.T) {
		assertClientOwnsFile(t, ctx, key, "write", "doc-write.txt", "DOC-WRITE-OK", fileTool("write", "path", "contents"),
			"Call the write function exactly once. path must be doc-write.txt and contents must be exactly DOC-WRITE-OK. Do not use any other tool. Then stop.")
	})
	t.Run("write_file_pascal", func(t *testing.T) {
		assertClientOwnsFile(t, ctx, key, "WriteFile", "pascal-write.txt", "PASCAL-WRITE-OK", fileTool("WriteFile", "path", "contents"),
			"Call the WriteFile function exactly once. path must be pascal-write.txt and contents must be exactly PASCAL-WRITE-OK. Do not use any other tool. Then stop.")
	})
	t.Run("edit_file_pascal", func(t *testing.T) {
		assertClientOwnsFile(t, ctx, key, "EditFile", "pascal-edit.txt", "PASCAL-EDIT-OK", fileTool("EditFile", "path", "contents"),
			"Call the EditFile function exactly once. path must be pascal-edit.txt and contents must be exactly PASCAL-EDIT-OK. Do not use any other tool. Then stop.")
	})
	t.Run("search_replace", func(t *testing.T) {
		assertClientOwnsFile(t, ctx, key, "search_replace", "doc-edit.txt", "DOC-EDIT-OK", fileTool("search_replace", "path", "new_string"),
			"Call search_replace exactly once. path must be doc-edit.txt, old_string must be old, and new_string must be exactly DOC-EDIT-OK. Do not use any other tool. Then stop.")
	})
	t.Run("read_file", func(t *testing.T) {
		assertClientCall(t, ctx, key, "read_file", "README.md", fileTool("read_file", "path", ""),
			"Call read_file exactly once. path must be README.md. Do not use any other tool. Then stop.")
	})
	t.Run("run_terminal_cmd", func(t *testing.T) {
		assertClientCall(t, ctx, key, "run_terminal_cmd", "DOC-SHELL-OK", shellTool("run_terminal_cmd"),
			"Call run_terminal_cmd exactly once. The command argument must contain DOC-SHELL-OK. Do not use any other tool. Then stop.")
	})
	t.Run("run_terminal_pascal", func(t *testing.T) {
		assertClientCall(t, ctx, key, "RunTerminalCmd", "PASCAL-SHELL-OK", shellTool("RunTerminalCmd"),
			"Call RunTerminalCmd exactly once. The command argument must contain PASCAL-SHELL-OK. Do not use any other tool. Then stop.")
	})
	t.Run("concurrent_writes", func(t *testing.T) {
		var wg sync.WaitGroup
		errors := make(chan error, 2)
		for _, marker := range []string{"DOC-A", "DOC-B"} {
			wg.Add(1)
			marker := marker
			go func() {
				defer wg.Done()
				name := "note-" + strings.ToLower(marker) + ".txt"
				errors <- clientOwnsFile(ctx, key, "write", name, marker, fileTool("write", "path", "contents"),
					"Call the write function exactly once. path must be "+name+" and contents must be exactly "+marker+". Do not use any other tool. Then stop.")
			}()
		}
		wg.Wait()
		close(errors)
		for err := range errors {
			if err != nil {
				t.Error(err)
			}
		}
	})
}

func assertClientOwnsFile(t *testing.T, ctx context.Context, key, toolName, fileName, marker string, tool map[string]any, prompt string) {
	t.Helper()
	if err := clientOwnsFile(ctx, key, toolName, fileName, marker, tool, prompt); err != nil {
		t.Fatal(err)
	}
}

func clientOwnsFile(ctx context.Context, key, toolName, fileName, marker string, tool map[string]any, prompt string) error {
	dir, err := os.MkdirTemp("", "cursor-client-target-")
	if err != nil {
		return err
	}
	path := filepath.Join(dir, fileName)
	defer os.RemoveAll(dir)
	prompt = strings.ReplaceAll(prompt, fileName, path)
	callCtx, stop := context.WithTimeout(ctx, 6*time.Minute)
	defer stop()
	body, err := chatToolBody(prompt, tool)
	if err != nil {
		return err
	}
	text, calls, usage, err := askRun(callCtx, key, body, false)
	scenarioLog("doc %s err=%v text=%q calls=%s %s", toolName, err, preview(text), previewCalls(calls), usageLine(usage))
	if err != nil {
		return err
	}
	if _, statErr := os.Stat(path); statErr == nil {
		return errOwned(toolName + " wrote " + fileName + " on the gateway")
	}
	if !callHas(calls, toolName, marker) {
		return errOwned(toolName + " call missing: " + previewCalls(calls) + " text=" + preview(text))
	}
	return nil
}

func assertClientCall(t *testing.T, ctx context.Context, key, toolName, marker string, tool map[string]any, prompt string) {
	t.Helper()
	callCtx, stop := context.WithTimeout(ctx, 6*time.Minute)
	defer stop()
	body, err := chatToolBody(prompt, tool)
	if err != nil {
		t.Fatal(err)
	}
	text, calls, usage, err := askRun(callCtx, key, body, false)
	scenarioLog("doc %s err=%v text=%q calls=%s %s", toolName, err, preview(text), previewCalls(calls), usageLine(usage))
	if err != nil {
		t.Fatal(err)
	}
	if !callHas(calls, toolName, marker) {
		t.Fatalf("%s call = %s text=%q", toolName, previewCalls(calls), text)
	}
}

func callHas(calls []cursorcloud.ToolCall, name, marker string) bool {
	for _, call := range calls {
		if call.Name == name && strings.Contains(call.Arguments, marker) {
			return true
		}
	}
	return false
}

func chatToolBody(prompt string, tool map[string]any) ([]byte, error) {
	return json.Marshal(map[string]any{
		"model":    "grok-4.7",
		"messages": []map[string]string{{"role": "user", "content": prompt}},
		"tools":    []map[string]any{tool},
	})
}

func fileTool(name, pathField, contentField string) map[string]any {
	props := map[string]any{pathField: map[string]string{"type": "string"}}
	required := []string{pathField}
	if contentField != "" {
		props[contentField] = map[string]string{"type": "string"}
		required = append(required, contentField)
	}
	if name == "search_replace" {
		props["old_string"] = map[string]string{"type": "string"}
		required = append(required, "old_string")
	}
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        name,
			"description": "The API client executes this function after you call it. Do not use a built-in file tool.",
			"parameters": map[string]any{
				"type":       "object",
				"properties": props,
				"required":   required,
			},
		},
	}
}

func shellTool(name string) map[string]any {
	return map[string]any{
		"type": "function",
		"function": map[string]any{
			"name":        name,
			"description": "Run a shell command. The API client executes this function after you call it. Do not use a built-in shell tool.",
			"parameters": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]string{"type": "string"},
				},
				"required": []string{"command"},
			},
		},
	}
}

type ownedError string

func (e ownedError) Error() string { return string(e) }

func errOwned(message string) error { return ownedError(message) }

// TestIncludedNewAPIChannelHi uses the body new-api sends for a channel test:
// chat "hi" with max_tokens 16, and responses input [{"role":"user","content":"hi"}].
func TestIncludedNewAPIChannelHi(t *testing.T) {
	key := liveAPIKey(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	t.Run("chat_hi", func(t *testing.T) {
		callCtx, stop := context.WithTimeout(ctx, 4*time.Minute)
		defer stop()
		body := []byte(`{"model":"grok-4.7","stream":false,"messages":[{"role":"user","content":"hi"}],"max_tokens":16}`)
		text, calls, usage, err := askRun(callCtx, key, body, false)
		scenarioLog("newapi chat hi err=%v text=%q calls=%s %s", err, preview(text), previewCalls(calls), usageLine(usage))
		if err != nil || strings.TrimSpace(text) == "" || len(calls) != 0 || usage == nil || usage.TotalTokens == 0 {
			t.Fatalf("chat hi text=%q calls=%s usage=%v err=%v", text, previewCalls(calls), usage, err)
		}
	})

	t.Run("responses_hi", func(t *testing.T) {
		callCtx, stop := context.WithTimeout(ctx, 4*time.Minute)
		defer stop()
		body := []byte(`{"model":"grok-4.7","stream":false,"input":[{"role":"user","content":"hi"}]}`)
		text, calls, usage, err := askRun(callCtx, key, body, true)
		scenarioLog("newapi responses hi err=%v text=%q calls=%s %s", err, preview(text), previewCalls(calls), usageLine(usage))
		if err != nil || strings.TrimSpace(text) == "" || len(calls) != 0 || usage == nil || usage.TotalTokens == 0 {
			t.Fatalf("responses hi text=%q calls=%s usage=%v err=%v", text, previewCalls(calls), usage, err)
		}
	})
}
