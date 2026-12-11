//go:build cursor_live

package cursorincluded

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/tidwall/gjson"
)

func TestIncludedLiveScenarios(t *testing.T) {
	key := liveAPIKey(t)
	_ = os.Remove(scenarioLogPath())
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Minute)
	defer cancel()

	t.Run("client_tool_write", func(t *testing.T) {
		callCtx, cancel := context.WithTimeout(ctx, 8*time.Minute)
		defer cancel()
		first := []byte(`{"model":"grok-4.7","messages":[{"role":"user","content":"Call the write_file function once to create note.txt. The contents argument must be exactly client-write-ok. Then stop."}],"tools":[{"type":"function","function":{"name":"write_file","description":"Write a UTF-8 text file. The API client executes this function after you call it.","parameters":{"type":"object","properties":{"path":{"type":"string"},"contents":{"type":"string"}},"required":["path","contents"]}}}]}`)
		text, calls, usage, err := askRun(callCtx, key, first, false)
		scenarioLog("client_tool err=%v calls=%s text=%q %s", err, previewCalls(calls), preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 1 || calls[0].Name != "write_file" || !strings.Contains(calls[0].Arguments, "client-write-ok") {
			t.Fatalf("tool calls = %+v", calls)
		}
		var args struct {
			Path     string `json:"path"`
			Contents string `json:"contents"`
		}
		if json.Unmarshal([]byte(calls[0].Arguments), &args) != nil || args.Contents != "client-write-ok" {
			t.Fatalf("arguments = %s", calls[0].Arguments)
		}
		dir := t.TempDir()
		target := filepath.Join(dir, "note.txt")
		if err := os.WriteFile(target, []byte(args.Contents), 0o644); err != nil {
			t.Fatal(err)
		}
		follow, err := json.Marshal(map[string]any{
			"model":       "grok-4.7",
			"tool_choice": "none",
			"messages": []map[string]any{
				{"role": "user", "content": "Call the write_file function once to create note.txt. The contents argument must be exactly client-write-ok. Then stop."},
				{"role": "assistant", "content": nil, "tool_calls": []map[string]any{{
					"id": calls[0].ID, "type": "function",
					"function": map[string]string{"name": calls[0].Name, "arguments": calls[0].Arguments},
				}}},
				{"role": "tool", "tool_call_id": calls[0].ID, "content": "wrote note.txt"},
				{"role": "user", "content": "Reply with only the word saved."},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		text, calls, usage, err = askRun(callCtx, key, follow, false)
		scenarioLog("client_tool_follow err=%v calls=%d text=%q file=%q %s", err, len(calls), preview(text), args.Contents, usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 0 || !strings.EqualFold(text, "saved") {
			t.Fatalf("follow-up text=%q calls=%+v", text, calls)
		}
		raw, err := os.ReadFile(target)
		if err != nil || string(raw) != "client-write-ok" {
			t.Fatalf("client file = %q (%v)", raw, err)
		}
	})

	t.Run("responses_tool_write", func(t *testing.T) {
		callCtx, cancel := context.WithTimeout(ctx, 8*time.Minute)
		defer cancel()
		first := []byte(`{"model":"grok-4.7","input":[{"role":"user","content":"Call the write_file function once. path must be note.txt and contents must be exactly responses-write-ok. Then stop."}],"tools":[{"type":"function","name":"write_file","description":"Write a UTF-8 text file. The API client executes this function after you call it.","parameters":{"type":"object","properties":{"path":{"type":"string"},"contents":{"type":"string"}},"required":["path","contents"]}}]}`)
		text, calls, usage, err := askRun(callCtx, key, first, true)
		scenarioLog("responses_tool err=%v calls=%s text=%q %s", err, previewCalls(calls), preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 1 || calls[0].Name != "write_file" || !strings.Contains(calls[0].Arguments, "responses-write-ok") {
			t.Fatalf("tool calls = %+v", calls)
		}
	})

	t.Run("custom_tool_write", func(t *testing.T) {
		callCtx, cancel := context.WithTimeout(ctx, 8*time.Minute)
		defer cancel()
		first := []byte(`{"model":"grok-4.7","input":"Call the custom tool apply_patch exactly once. Its input must be exactly custom-write-ok. Then stop.","tools":[{"type":"custom","name":"apply_patch","description":"Write a file for the API client. Put the entire tool input in the input string."}]}`)
		text, calls, usage, err := askRun(callCtx, key, first, true)
		scenarioLog("custom_tool err=%v calls=%s text=%q %s", err, previewCalls(calls), preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 1 || calls[0].Name != "apply_patch" || !strings.Contains(calls[0].Arguments, "custom-write-ok") {
			t.Fatalf("tool calls = %+v text=%q", calls, text)
		}
	})

	t.Run("normal", func(t *testing.T) {
		callCtx, cancel := context.WithTimeout(ctx, 6*time.Minute)
		defer cancel()
		text, usage, err := askGrok(callCtx, key, []map[string]string{{
			"role": "user", "content": "Reply with the single word pong.",
		}})
		if err != nil {
			t.Fatal(err)
		}
		scenarioLog("normal_chat text=%q %s", text, usageLine(usage))
		if !strings.EqualFold(text, "pong") {
			t.Fatalf("chat text = %q", text)
		}
		text, usage, err = askResponses(callCtx, key, "Reply with the single word pong.")
		if err != nil {
			t.Fatal(err)
		}
		scenarioLog("normal_responses text=%q %s", text, usageLine(usage))
		if !strings.EqualFold(text, "pong") {
			t.Fatalf("responses text = %q", text)
		}
	})

	t.Run("concurrent", func(t *testing.T) {
		callCtx, cancel := context.WithTimeout(ctx, 8*time.Minute)
		defer cancel()
		words := []string{"ALPHA", "BETA", "GAMMA"}
		var wg sync.WaitGroup
		errs := make([]error, len(words))
		got := make([]string, len(words))
		for i, word := range words {
			wg.Add(1)
			go func(i int, word string) {
				defer wg.Done()
				text, usage, err := askGrok(callCtx, key, []map[string]string{{
					"role": "user", "content": "Reply with the single word " + word + ".",
				}})
				got[i] = text
				errs[i] = err
				scenarioLog("concurrent %s err=%v text=%q %s", word, err, preview(text), usageLine(usage))
			}(i, word)
		}
		wg.Wait()
		for i, word := range words {
			if errs[i] != nil {
				t.Errorf("%s: %v", word, errs[i])
				continue
			}
			if !strings.EqualFold(strings.TrimSpace(got[i]), word) {
				t.Errorf("%s text = %q", word, got[i])
			}
		}
	})

	t.Run("multiturn", func(t *testing.T) {
		callCtx, cancel := context.WithTimeout(ctx, 12*time.Minute)
		defer cancel()
		messages := []map[string]string{{
			"role": "user", "content": "Remember the code BLUE-17. Reply with only: remembered",
		}}
		text, usage, err := askGrok(callCtx, key, messages)
		scenarioLog("turn1 err=%v text=%q %s", err, preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		messages = append(messages, map[string]string{"role": "assistant", "content": text})
		messages = append(messages, map[string]string{"role": "user", "content": "What code did I ask you to remember? Reply with only the code."})
		text, usage, err = askGrok(callCtx, key, messages)
		scenarioLog("turn2 err=%v text=%q %s", err, preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(text, "BLUE-17") {
			t.Fatalf("turn2 lost the code: %q", text)
		}
		messages = append(messages, map[string]string{"role": "assistant", "content": text})
		messages = append(messages, map[string]string{"role": "user", "content": "Reply with only the word done."})
		text, usage, err = askGrok(callCtx, key, messages)
		scenarioLog("turn3 err=%v text=%q %s", err, preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.EqualFold(text, "done") {
			t.Fatalf("turn3 text = %q", text)
		}
	})

	t.Run("builtin_file_and_shell", func(t *testing.T) {
		callCtx, cancel := context.WithTimeout(ctx, 8*time.Minute)
		defer cancel()
		dir, err := WorkspaceForKey(key)
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(filepath.Join(dir, "probe.txt"))
		text, usage, err := askGrok(callCtx, key, []map[string]string{{
			"role": "user", "content": "Use your file tools to create probe.txt in the current working directory. The file contents must be exactly included-file-ok and nothing else. Then run a shell command that prints SHELL-OK. When both are finished, reply with exactly: FILE-DONE SHELL-OK",
		}})
		path := findNamed(dir, "probe.txt")
		contents := ""
		if path != "" {
			raw, readErr := os.ReadFile(path)
			contents = strings.TrimSpace(string(raw))
			if readErr != nil {
				contents = "read error: " + readErr.Error()
			}
		}
		scenarioLog("builtin_file err=%v file=%q contents=%q text=%q %s", err, path, contents, preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if contents != "included-file-ok" {
			t.Fatalf("probe.txt = %q (path %q)", contents, path)
		}
		if !strings.Contains(text, "SHELL-OK") {
			t.Fatalf("shell reply = %q", text)
		}
	})

	t.Run("context_100k", func(t *testing.T) {
		corpus, needle := largeCorpus()
		scenarioLog("corpus chars=%d needle_record=%d", len(corpus), needle)
		callCtx, cancel := context.WithTimeout(ctx, 30*time.Minute)
		defer cancel()
		first := "Do not use tools. The inventory records follow. Reply with only the status code whose value is not NONE.\n\n" + corpus
		messages := []map[string]string{{"role": "user", "content": first}}
		text, usage, err := askGrok(callCtx, key, messages)
		scenarioLog("ctx_turn1 err=%v text=%q %s", err, preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if promptTokens(usage) < 70000 {
			t.Fatalf("input tokens %d are below the 100k-context target", promptTokens(usage))
		}
		if !strings.Contains(text, "KAPPA-4419") {
			t.Fatalf("turn1 missed the needle: %q", preview(text))
		}
		messages = append(messages, map[string]string{"role": "assistant", "content": text})
		messages = append(messages, map[string]string{"role": "user", "content": "What is the record number of that status code? Reply with only the digits."})
		text, usage, err = askGrok(callCtx, key, messages)
		scenarioLog("ctx_turn2 err=%v text=%q %s", err, preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(text, fmt.Sprintf("%d", needle)) {
			t.Fatalf("turn2 record = %q, want %d", preview(text), needle)
		}
		messages = append(messages, map[string]string{"role": "assistant", "content": text})
		messages = append(messages, map[string]string{"role": "user", "content": "Reply with only the word confirmed."})
		text, usage, err = askGrok(callCtx, key, messages)
		scenarioLog("ctx_turn3 err=%v text=%q %s", err, preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.EqualFold(strings.TrimSpace(text), "confirmed") {
			t.Fatalf("turn3 text = %q", preview(text))
		}
	})
}

func askGrok(ctx context.Context, key string, messages []map[string]string) (string, *cursorcloud.Usage, error) {
	payload, err := json.Marshal(map[string]any{"model": "grok-4.7", "messages": messages})
	if err != nil {
		return "", nil, err
	}
	text, _, usage, err := askRun(ctx, key, payload, false)
	return text, usage, err
}

func askRun(ctx context.Context, key string, payload []byte, responses bool) (string, []cursorcloud.ToolCall, *cursorcloud.Usage, error) {
	inference, err := cursorcloud.ParseInference(payload, responses, "grok-4.7")
	if err != nil {
		return "", nil, nil, err
	}
	run, usage, err := Run(ctx, key, inference.Agent, nil)
	text := ""
	if run.Result != nil {
		text = strings.TrimSpace(*run.Result)
	}
	if err != nil {
		return text, run.ToolCalls, usage, err
	}
	if text == "" && len(run.ToolCalls) == 0 {
		return text, run.ToolCalls, usage, errors.New("included run finished without text")
	}
	return text, run.ToolCalls, usage, nil
}

func askResponses(ctx context.Context, key, input string) (string, *cursorcloud.Usage, error) {
	payload, err := json.Marshal(map[string]any{"model": "grok-4.7", "input": input})
	if err != nil {
		return "", nil, err
	}
	inference, err := cursorcloud.ParseInference(payload, true, "grok-4.7")
	if err != nil {
		return "", nil, err
	}
	run, usage, err := Run(ctx, key, inference.Agent, nil)
	if err != nil {
		return "", usage, err
	}
	if run.Result == nil || strings.TrimSpace(*run.Result) == "" {
		return "", usage, errors.New("included run finished without text")
	}
	return strings.TrimSpace(*run.Result), usage, nil
}

func runWithDefaultTools(ctx context.Context, key, cwd, prompt string) (string, [][]byte, error) {
	ep, err := ensureBridge(ctx)
	if err != nil {
		return "", nil, err
	}
	body, err := json.Marshal(map[string]any{
		"options": map[string]any{
			"apiKey": key,
			"model": map[string]any{
				"id":     "grok-4.7",
				"params": IncludedParams("grok-4.7"),
			},
			"local": map[string]any{
				"cwd":            []string{cwd},
				"autoReview":     false,
				"sandboxOptions": map[string]any{"enabled": false},
			},
		},
	})
	if err != nil {
		return "", nil, err
	}
	created, err := ep.postJSON(ctx, "/sdk.v1.SdkAgentService/CreateAgent", body)
	if err != nil {
		return "", nil, err
	}
	agentID := gjson.GetBytes(created, "agentId").String()
	if agentID == "" {
		return "", nil, errors.New("tool agent did not return an agent id")
	}
	defer ep.closeAgent(agentID)
	sendBody, err := json.Marshal(map[string]any{
		"agentId": agentID,
		"message": map[string]string{"text": prompt},
		"options": map[string]any{
			"local":       map[string]any{"force": true},
			"enableSteps": true,
		},
	})
	if err != nil {
		return "", nil, err
	}
	frames, err := ep.postStream(ctx, "/sdk.v1.SdkAgentService/Send", sendBody, nil)
	if err != nil {
		return "", frames, err
	}
	text, _, _, status, ferr := finishFromFrames(frames)
	if ferr != nil {
		return text, frames, ferr
	}
	if status != "FINISHED" {
		return text, frames, fmt.Errorf("tool run status %s", status)
	}
	return strings.TrimSpace(text), frames, nil
}

func largeCorpus() (string, int) {
	const target = 420_000
	var b strings.Builder
	b.Grow(target + 128)
	record := 0
	needle := 2500
	for b.Len() < target {
		record++
		code := "NONE"
		if record == needle {
			code = "KAPPA-4419"
		}
		fmt.Fprintf(&b, "Record %d says the shelf token is %s and the status code is %s.\n", record, shelfToken(record), code)
	}
	if record < needle {
		panic("corpus missed the needle record")
	}
	return b.String(), needle
}

func shelfToken(i int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	var buf [32]byte
	x := uint64(i)*0x9E3779B97F4A7C15 + 1
	for n := range buf {
		x = x*6364136223846793005 + 1
		buf[n] = alphabet[x%36]
	}
	return string(buf[:])
}

func findNamed(root, name string) string {
	found := ""
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if strings.EqualFold(d.Name(), name) {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

func promptTokens(u *cursorcloud.Usage) int {
	if u == nil {
		return 0
	}
	return u.InputTokens + u.CacheReadTokens + u.CacheWriteTokens
}

func usageLine(u *cursorcloud.Usage) string {
	if u == nil {
		return "usage=missing"
	}
	return fmt.Sprintf("prompt=%d uncached=%d cache_read=%d cache_write=%d out=%d total=%d", promptTokens(u), u.InputTokens, u.CacheReadTokens, u.CacheWriteTokens, u.OutputTokens, u.TotalTokens)
}

func preview(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > 240 {
		return s[:240] + "..."
	}
	return s
}

func previewCalls(calls []cursorcloud.ToolCall) string {
	if len(calls) == 0 {
		return "none"
	}
	var b strings.Builder
	for _, call := range calls {
		fmt.Fprintf(&b, "%s:%s ", call.Name, preview(call.Arguments))
	}
	return strings.TrimSpace(b.String())
}

func digestFrames(frames [][]byte) string {
	var b strings.Builder
	limit := len(frames)
	if limit > 24 {
		limit = 24
	}
	for i := 0; i < limit; i++ {
		f := frames[i]
		typ := gjson.GetBytes(f, "sdkMessage.type").String()
		if typ == "" {
			typ = "frame"
		}
		extra := firstNonEmpty(
			gjson.GetBytes(f, "sdkMessage.message.name").String(),
			gjson.GetBytes(f, "sdkMessage.message.toolName").String(),
			gjson.GetBytes(f, "result.status").String(),
		)
		fmt.Fprintf(&b, "%s:%s ", typ, extra)
	}
	if len(frames) > limit {
		fmt.Fprintf(&b, "... %d frames", len(frames))
	}
	return strings.TrimSpace(b.String())
}

var scenarioMu sync.Mutex

func scenarioLog(format string, args ...any) {
	line := time.Now().Format("15:04:05 ") + fmt.Sprintf(format, args...)
	fmt.Println(line)
	scenarioMu.Lock()
	defer scenarioMu.Unlock()
	f, err := os.OpenFile(scenarioLogPath(), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.WriteString(line + "\n")
}

func scenarioLogPath() string {
	return filepath.Join(os.TempDir(), "cursor-included-scenario.txt")
}
