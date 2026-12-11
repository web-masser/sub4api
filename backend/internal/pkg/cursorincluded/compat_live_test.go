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
)

// TestIncludedCompatLive sends real grok-4.7 requests that look like agent
// traffic: extra OpenAI fields, nulls, wrong JSON types, missing content,
// tool calls, a client file write, and a short conversation.
func TestIncludedCompatLive(t *testing.T) {
	key := liveAPIKey(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	t.Run("chat_extra_missing_wrong", func(t *testing.T) {
		callCtx, cancel := context.WithTimeout(ctx, 6*time.Minute)
		defer cancel()
		body := []byte(`{
			"model":"grok-4.7",
			"temperature":0.2,
			"max_tokens":"32",
			"top_p":1,
			"stream":null,
			"store":"false",
			"user":null,
			"n":"1",
			"metadata":null,
			"parallel_tool_calls":true,
			"reasoning_effort":"low",
			"response_format":{"type":"text"},
			"stream_options":{"include_usage":"true"},
			"tool_choice":"none",
			"messages":[
				{"role":"system","name":null,"content":"Follow the latest user instruction exactly."},
				{"role":"user","content":[{"type":"text","text":"The secret code is PINE.","cache_control":{"type":"ephemeral"},"annotations":[]}]},
				{"role":"assistant","content":"","reasoning_content":"list the files","tool_calls":[{"id":"call_list","type":"function","function":{"name":"list","arguments":{"path":"."}}}]},
				{"role":"tool","tool_call_id":"call_list","content":""},
				{"role":"assistant","content":[{"type":"thinking","thinking":"search next"},{"type":"text","text":null}],"tool_calls":[{"id":"call_search","name":"search","arguments":{}}]},
				{"role":"tool","tool_call_id":"call_search","content":null},
				{"content":null},
				{"role":"tool","tool_call_id":"call_obj","content":{"stdout":"README.md","stderr":"","cache_control":{"type":"ephemeral"}}},
				{"role":"user","content":"Reply with only the secret code."}
			],
			"tools":[null,{"type":"function","function":{"name":"list","parameters":[],"strict":true}},{"type":"web_search_20250305"}]
		}`)
		text, calls, usage, err := askRun(callCtx, key, body, false)
		scenarioLog("compat_chat err=%v calls=%d text=%q %s", err, len(calls), preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.ToUpper(text), "PINE") {
			t.Fatalf("text = %q", text)
		}
		if usage == nil || usage.TotalTokens <= 0 {
			t.Fatalf("usage = %+v", usage)
		}
	})

	t.Run("responses_extra_missing_wrong", func(t *testing.T) {
		callCtx, cancel := context.WithTimeout(ctx, 6*time.Minute)
		defer cancel()
		body := []byte(`{
			"model":"grok-4.7",
			"stream":"false",
			"store":null,
			"max_output_tokens":64,
			"reasoning":{"effort":"low"},
			"text":{"format":{"type":"text"}},
			"tool_choice":"none",
			"input":[
				{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"the code is OAK"}],"encrypted_content":"secret"},
				{"type":"item_reference","id":"item_1"},
				{"type":"message","role":"user","content":[{"type":"input_text","text":"Remember the code OAK.","annotations":[],"logprobs":null}]},
				{"type":"function_call","call_id":"call_9","name":"write_file","arguments":{"path":"a.txt"}},
				{"type":"function_call_output","call_id":"call_9","output":""},
				{"role":"user","content":"Reply with only the code."}
			],
			"tools":{"type":"function","name":"write_file","parameters":[]}
		}`)
		text, calls, usage, err := askRun(callCtx, key, body, true)
		scenarioLog("compat_responses err=%v calls=%d text=%q %s", err, len(calls), preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.ToUpper(text), "OAK") {
			t.Fatalf("text = %q", text)
		}
	})

	t.Run("tool_write_file", func(t *testing.T) {
		callCtx, cancel := context.WithTimeout(ctx, 8*time.Minute)
		defer cancel()
		first := []byte(`{"model":"grok-4.7","messages":[{"role":"user","content":"Call the write_file function once to create note.txt. The contents argument must be exactly client-write-ok. Then stop."}],"tools":[{"type":"function","function":{"name":"write_file","description":"Write a UTF-8 text file. The API client executes this function after you call it.","parameters":{"type":"object","properties":{"path":{"type":"string"},"contents":{"type":"string"}},"required":["path","contents"]}}}]}`)
		text, calls, usage, err := askRun(callCtx, key, first, false)
		scenarioLog("compat_tool err=%v calls=%s text=%q %s", err, previewCalls(calls), preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if len(calls) != 1 || calls[0].Name != "write_file" || !strings.Contains(calls[0].Arguments, "client-write-ok") {
			t.Fatalf("tool calls = %+v text=%q", calls, text)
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
				{"role": "assistant", "content": "", "tool_calls": []map[string]any{{
					"id": calls[0].ID, "type": "function",
					"function": map[string]any{"name": calls[0].Name, "arguments": json.RawMessage(calls[0].Arguments)},
				}}},
				{"role": "tool", "tool_call_id": calls[0].ID, "content": nil},
				{"role": "user", "content": "The file was written. Reply with only the word saved."},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		text, calls, usage, err = askRun(callCtx, key, follow, false)
		scenarioLog("compat_tool_follow err=%v calls=%d text=%q %s", err, len(calls), preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(target)
		if err != nil || string(raw) != "client-write-ok" {
			t.Fatalf("client file = %q (%v)", raw, err)
		}
		if len(calls) != 0 || !strings.EqualFold(strings.TrimSpace(text), "saved") {
			t.Fatalf("follow-up text=%q calls=%+v", text, calls)
		}
	})

	t.Run("conversation", func(t *testing.T) {
		callCtx, cancel := context.WithTimeout(ctx, 8*time.Minute)
		defer cancel()
		messages := []map[string]string{{
			"role": "user", "content": "Remember the code BLUE-17. Reply with only: remembered",
		}}
		text, usage, err := askGrok(callCtx, key, messages)
		scenarioLog("compat_turn1 err=%v text=%q %s", err, preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		messages = append(messages, map[string]string{"role": "assistant", "content": text})
		messages = append(messages, map[string]string{"role": "user", "content": "What code did I ask you to remember? Reply with only the code."})
		text, usage, err = askGrok(callCtx, key, messages)
		scenarioLog("compat_turn2 err=%v text=%q %s", err, preview(text), usageLine(usage))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(text, "BLUE-17") {
			t.Fatalf("turn2 lost the code: %q", text)
		}
	})
}
