//go:build cursor_live

package cursorincluded

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

// TestIncludedToolMatrix checks the built-in file tools and a natural client write.
func TestIncludedToolMatrix(t *testing.T) {
	key := liveAPIKey(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()

	t.Run("builtin_write_read_grep_delete", func(t *testing.T) {
		dir, err := WorkspaceForKey(key)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "matrix.txt")
		_ = os.Remove(path)
		callCtx, stop := context.WithTimeout(ctx, 8*time.Minute)
		defer stop()
		prompt := "Use the built-in file tools in the current working directory. Do not use the shell.\n" +
			"1. Create matrix.txt containing exactly MATRIX-WRITE-OK and nothing else.\n" +
			"2. Read matrix.txt.\n" +
			"3. Search the directory for MATRIX-WRITE-OK.\n" +
			"4. Delete matrix.txt.\n" +
			"Reply with one line: WRITE=ok READ=ok GREP=ok DELETE=ok. If a tool fails, replace ok with the error."
		text, frames, err := runWithDefaultTools(callCtx, key, dir, prompt)
		_, statErr := os.Stat(path)
		left := statErr == nil
		scenarioLog("matrix err=%v left=%v text=%q tools=%s", err, left, preview(text), toolStatusDigest(frames))
		if err != nil {
			t.Fatal(err)
		}
		if left {
			raw, _ := os.ReadFile(path)
			t.Fatalf("matrix.txt still exists: %q tools=%s", strings.TrimSpace(string(raw)), toolStatusDigest(frames))
		}
		for _, name := range []string{"edit", "read", "grep", "delete"} {
			if !toolSeen(frames, name) {
				t.Errorf("built-in %s was not called; tools=%s", name, toolStatusDigest(frames))
			}
		}
	})

	t.Run("builtin_write_tool", func(t *testing.T) {
		dir, err := WorkspaceForKey(key)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "write-only.txt")
		_ = os.Remove(path)
		callCtx, stop := context.WithTimeout(ctx, 6*time.Minute)
		defer stop()
		prompt := "Call the Write tool exactly once to create write-only.txt in the current working directory. The fileText must be exactly WRITE-TOOL-OK. Do not use Edit, Shell, or Delete. After the Write tool finishes, reply with only WRITE-TOOL-DONE."
		text, frames, err := runWithDefaultTools(callCtx, key, dir, prompt)
		raw, readErr := os.ReadFile(path)
		scenarioLog("write_tool err=%v readErr=%v contents=%q text=%q tools=%s", err, readErr, strings.TrimSpace(string(raw)), preview(text), toolStatusDigest(frames))
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(raw)) != "WRITE-TOOL-OK" {
			t.Fatalf("write-only.txt = %q tools=%s text=%q", strings.TrimSpace(string(raw)), toolStatusDigest(frames), text)
		}
	})

	t.Run("natural_client_write", func(t *testing.T) {
		callCtx, stop := context.WithTimeout(ctx, 6*time.Minute)
		defer stop()
		body := []byte(`{"model":"grok-4.7","messages":[{"role":"user","content":"Save the sentence NATURAL-CLIENT-OK into note.txt."}],"tools":[{"type":"function","function":{"name":"write_file","description":"Write a UTF-8 text file. The API client executes this function after you call it.","parameters":{"type":"object","properties":{"path":{"type":"string"},"contents":{"type":"string"}},"required":["path","contents"]}}}]}`)
		text, calls, usage, err := askRun(callCtx, key, body, false)
		scenarioLog("natural_client err=%v text=%q calls=%s %s", err, preview(text), previewCalls(calls), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) == 0 || calls[0].Name != "write_file" || !strings.Contains(calls[0].Arguments, "NATURAL-CLIENT-OK") {
			t.Fatalf("client write = %s text=%q", previewCalls(calls), text)
		}
	})

	t.Run("client_tool_and_builtin_write", func(t *testing.T) {
		dir, err := WorkspaceForKey(key)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "both.txt")
		_ = os.Remove(path)
		callCtx, stop := context.WithTimeout(ctx, 8*time.Minute)
		defer stop()
		body := []byte(`{"model":"grok-4.7","messages":[{"role":"user","content":"Do both steps, then stop.\n1. Call the client function echo_token exactly once. The value argument must be exactly TOKEN-OK.\n2. Use a built-in file tool to create both.txt in the current working directory. The file contents must be exactly FILE-AND-TOOL-OK. Do not use the shell."}],"tools":[{"type":"function","function":{"name":"echo_token","description":"Echo a token. The API client executes this function after you call it.","parameters":{"type":"object","properties":{"value":{"type":"string"}},"required":["value"]}}}]}`)
		text, calls, usage, err := askRun(callCtx, key, body, false)
		raw, readErr := os.ReadFile(path)
		scenarioLog("both err=%v readErr=%v file=%q calls=%s text=%q %s", err, readErr, strings.TrimSpace(string(raw)), previewCalls(calls), preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(string(raw)) != "FILE-AND-TOOL-OK" {
			t.Fatalf("both.txt = %q text=%q calls=%s", strings.TrimSpace(string(raw)), text, previewCalls(calls))
		}
		ok := false
		for _, call := range calls {
			if call.Name == "echo_token" && strings.Contains(call.Arguments, "TOKEN-OK") {
				ok = true
			}
		}
		if !ok {
			t.Fatalf("client tool missing: %s text=%q", previewCalls(calls), text)
		}
	})
}

func toolSeen(frames [][]byte, name string) bool {
	name = strings.ToLower(name)
	for _, frame := range frames {
		if gjson.GetBytes(frame, "sdkMessage.type").String() != "tool_call" {
			continue
		}
		got := strings.ToLower(firstNonEmpty(
			gjson.GetBytes(frame, "sdkMessage.message.name").String(),
			gjson.GetBytes(frame, "sdkMessage.message.toolName").String(),
			gjson.GetBytes(frame, "sdkMessage.message.type").String(),
		))
		if got == name || strings.Contains(got, name) {
			return true
		}
	}
	return false
}

func toolStatusDigest(frames [][]byte) string {
	var b strings.Builder
	seen := map[string]bool{}
	for _, frame := range frames {
		if gjson.GetBytes(frame, "sdkMessage.type").String() != "tool_call" {
			continue
		}
		msg := gjson.GetBytes(frame, "sdkMessage.message")
		name := firstNonEmpty(msg.Get("name").String(), msg.Get("toolName").String(), msg.Get("type").String())
		status := firstNonEmpty(msg.Get("status").String(), msg.Get("result.status").String())
		errText := firstNonEmpty(msg.Get("result.error.message").String(), msg.Get("error.message").String(), msg.Get("result.error").String())
		key := name + ":" + status
		if errText != "" {
			key += ":" + preview(errText)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		fmtAppend(&b, key)
	}
	if b.Len() == 0 {
		return digestFrames(frames)
	}
	return strings.TrimSpace(b.String())
}

func fmtAppend(b *strings.Builder, key string) {
	if b.Len() > 0 {
		b.WriteByte(' ')
	}
	b.WriteString(key)
}
