package cursorcloud

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCursorInferencePreservesUnicodeWorkspacePath(t *testing.T) {
	const path = `E:\中转项目\omni\OmniRoute\README.md`
	body, err := json.Marshal(map[string]any{
		"model": "grok-4.7",
		"messages": []map[string]string{{
			"role":    "user",
			"content": "Read this file: " + path,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	got, err := ParseInference(body, false, "grok-4.7")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Agent.Prompt.Text, path) {
		t.Fatalf("workspace path changed during request parsing: %q", got.Agent.Prompt.Text)
	}
}

func TestIncludedToolOutputsPreserveLongUTF8FileContents(t *testing.T) {
	const toolCallID = "call_ci_utf8_contents"
	contents := strings.Repeat("山川、鹈鹕🪶：远方的田野与小路。\n", 1400)
	if len([]rune(contents)) < 8000 {
		t.Fatalf("test payload must exceed 8000 characters: %d", len([]rune(contents)))
	}

	tests := []struct {
		name      string
		responses bool
	}{
		{name: "chat_completions"},
		{name: "responses", responses: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body map[string]any
			if tt.responses {
				body = map[string]any{
					"model": "grok-4.7",
					"input": []any{
						map[string]string{"role": "user", "content": "继续编辑这个文件"},
						map[string]any{"type": "function_call_output", "call_id": toolCallID, "output": contents},
					},
					"tools": []any{map[string]any{"type": "function", "name": "write_file", "parameters": map[string]any{"type": "object"}}},
				}
			} else {
				body = map[string]any{
					"model": "grok-4.7",
					"messages": []any{
						map[string]string{"role": "user", "content": "继续编辑这个文件"},
						map[string]any{"role": "tool", "tool_call_id": toolCallID, "content": contents},
					},
					"tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "write_file", "parameters": map[string]any{"type": "object"}}}},
				}
			}
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			got, err := ParseInference(raw, tt.responses, "grok-4.7")
			if err != nil {
				t.Fatal(err)
			}
			wantTail := "TOOL id=" + toolCallID + ":\n" + contents
			if !strings.HasSuffix(got.Agent.Prompt.Text, wantTail) {
				t.Fatalf("tool output changed during %s parsing: got_tail=%q want_bytes=%d", tt.name, tailForTest(got.Agent.Prompt.Text, 96), len(wantTail))
			}
		})
	}
}

func TestIncludedImageInputsSupportChatAndResponsesInlineImages(t *testing.T) {
	const imageData = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a10kAAAAASUVORK5CYII="
	tests := []struct {
		name      string
		responses bool
		body      string
	}{
		{
			name: "chat_completions",
			body: `{"model":"grok-4.7","messages":[{"role":"user","content":[{"type":"text","text":"这是什么？"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + imageData + `"}}]}]}`,
		},
		{
			name:      "responses",
			responses: true,
			body:      `{"model":"grok-4.7","input":[{"role":"user","content":[{"type":"input_text","text":"这是什么？"},{"type":"input_image","image_url":"data:image/png;base64,` + imageData + `"}]}]}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseInference([]byte(tc.body), tc.responses, "grok-4.7")
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Agent.Prompt.Images) != 1 {
				t.Fatalf("parsed images = %+v", got.Agent.Prompt.Images)
			}
			image := got.Agent.Prompt.Images[0]
			if image.MIMEType != "image/png" || image.Data != imageData || image.URL != "" {
				t.Fatalf("parsed image = %+v", image)
			}
			if !strings.Contains(got.Agent.Prompt.Text, "这是什么？") || !strings.Contains(got.Agent.Prompt.Text, "[image 1]") {
				t.Fatalf("prompt text lost its image reference: %q", got.Agent.Prompt.Text)
			}
		})
	}
}

func TestIncludedImageURLIsRejectedButCloudImageURLRemainsSupported(t *testing.T) {
	const url = "https://images.example.test/photo.png"
	included := []byte(`{"model":"grok-4.7","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + url + `"}}]}]}`)
	if _, err := ParseInference(included, false, "grok-4.7"); err == nil || !strings.Contains(err.Error(), "HTTP image URLs are not supported") {
		t.Fatalf("included HTTP image URL error = %v", err)
	}

	cloud := []byte(`{"model":"composer-latest","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"` + url + `"}}]}]}`)
	got, err := ParseInference(cloud, false, "composer-latest")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Agent.Prompt.Images) != 1 || got.Agent.Prompt.Images[0].URL != url {
		t.Fatalf("cloud image URL changed: %+v", got.Agent.Prompt.Images)
	}
}

func tailForTest(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) > maxRunes {
		runes = runes[len(runes)-maxRunes:]
	}
	return string(runes)
}

func TestIncludedGrokAcceptsFunctionToolsAndHistory(t *testing.T) {
	body := []byte(`{"model":"grok-4.7","messages":[{"role":"user","content":"write it"},{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"a.txt\"}"}}]},{"role":"tool","tool_call_id":"call_1","content":"wrote a.txt"}],"tools":[{"type":"function","function":{"name":"write_file","description":"Write a file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}]}`)
	got, err := ParseInference(body, false, "grok-4.7")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Agent.Tools) != 1 || got.Agent.Tools[0].Name != "write_file" {
		t.Fatalf("tools = %+v", got.Agent.Tools)
	}
	if !strings.Contains(got.Agent.Prompt.Text, "call_1") || !strings.Contains(got.Agent.Prompt.Text, "wrote a.txt") {
		t.Fatalf("prompt = %s", got.Agent.Prompt.Text)
	}

	responses := []byte(`{"model":"grok-4.7","input":[{"role":"user","content":"hi"},{"type":"function_call","call_id":"call_9","name":"write_file","arguments":"{\"path\":\"a.txt\"}"},{"type":"function_call_output","call_id":"call_9","output":"wrote"}],"tools":[{"type":"function","function":{"name":"write_file","parameters":{"type":"object"}}}]}`)
	got, err = ParseInference(responses, true, "grok-4.7")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Agent.Prompt.Text, "call_9") || !strings.Contains(got.Agent.Prompt.Text, "TOOL id=call_9") {
		t.Fatalf("responses prompt = %s", got.Agent.Prompt.Text)
	}

	if _, err := ParseInference([]byte(`{"model":"composer-2.5","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"write_file"}}]}`), false, "composer-2.5"); err == nil || !strings.Contains(err.Error(), "tools") {
		t.Fatalf("cloud models must reject tools, got %v", err)
	}
}

func TestIncludedToolsAcceptResponsesAndCustomShapes(t *testing.T) {
	body := []byte(`{"model":"grok-4.7","input":"write it","tools":[{"type":"function","name":"write_file","description":"Write a file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}},{"type":"web_search"},"apply_patch",{"type":"namespace","name":"files","tools":[{"type":"function","name":"read_file","parameters":{"type":"object"}}]}]}`)
	got, err := ParseInference(body, true, "grok-4.7")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Agent.Tools) != 3 {
		t.Fatalf("tools = %+v", got.Agent.Tools)
	}
	if got.Agent.FunctionNames["write_file"] != true || got.Agent.FunctionNames["files__read_file"] != true {
		t.Fatalf("functions = %+v", got.Agent.FunctionNames)
	}
	if !got.Agent.CustomNames["apply_patch"] {
		t.Fatalf("custom = %+v", got.Agent.CustomNames)
	}
	if got.Agent.NamespaceTools["files__read_file"].Name != "read_file" {
		t.Fatalf("namespace = %+v", got.Agent.NamespaceTools)
	}
	history := []byte(`{"model":"grok-4.7","input":[{"type":"custom_tool_call","call_id":"call_2","name":"apply_patch","input":"custom-write-ok"},{"type":"custom_tool_call_output","call_id":"call_2","output":"wrote"}]}`)
	got, err = ParseInference(history, true, "grok-4.7")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Agent.Prompt.Text, "custom-write-ok") || !strings.Contains(got.Agent.Prompt.Text, "wrote") {
		t.Fatalf("prompt = %s", got.Agent.Prompt.Text)
	}
}

func TestIncludedToolsDoNotInjectAdditionalPromptRules(t *testing.T) {
	for _, tc := range []struct {
		name string
		body []byte
		resp bool
	}{
		{
			name: "chat",
			body: []byte(`{"model":"grok-4.7","messages":[{"role":"user","content":"Edit README.md."}],"tools":[{"type":"function","function":{"name":"write_file","parameters":{"type":"object","properties":{"path":{"type":"string"},"contents":{"type":"string"}}}}}]}`),
		},
		{
			name: "responses",
			body: []byte(`{"model":"grok-4.7","instructions":"Only follow these caller-provided instructions.","input":"Edit README.md.","tools":[{"type":"function","name":"write_file","parameters":{"type":"object","properties":{"path":{"type":"string"},"contents":{"type":"string"}}}}]}`),
			resp: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseInference(tc.body, tc.resp, "grok-4.7")
			if err != nil {
				t.Fatal(err)
			}
			for _, extra := range []string{"You must call", "Do not use a built-in", "Answer from the conversation only", "offline bridge fixture", "bridge-proof", "BRIDGE_E2E_COMPLETE"} {
				if strings.Contains(got.Agent.Prompt.Text, extra) {
					t.Fatalf("prompt contains a gateway-authored rule %q: %s", extra, got.Agent.Prompt.Text)
				}
			}
			if tc.resp && !strings.Contains(got.Agent.Prompt.Text, "Only follow these caller-provided instructions.") {
				t.Fatalf("caller instructions were removed: %s", got.Agent.Prompt.Text)
			}
		})
	}
}

func TestIncludedFunctionSelectionAndToolOutputs(t *testing.T) {
	body := []byte(`{"model":"grok-4.7","tool_choice":{"type":"function","function":{"name":"write_file"}},"messages":[{"role":"user","content":"Save the README"},{"role":"assistant","tool_calls":[{"id":"call_read","type":"function","function":{"name":"read_file","arguments":"{\"path\":\"README.md\"}"}},{"id":"call_write","type":"function","function":{"name":"write_file","arguments":"{\"path\":\"README.md\",\"contents\":\"updated\"}"}}]},{"role":"tool","tool_call_id":"call_read","content":"old contents"},{"role":"tool","tool_call_id":"call_write","content":"saved"}],"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}},{"type":"function","function":{"name":"write_file","parameters":{"type":"object"}}}]}`)
	got, err := ParseInference(body, false, "grok-4.7")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Agent.Tools) != 1 || got.Agent.Tools[0].Name != "write_file" {
		t.Fatalf("named tool_choice exposed the wrong functions: %+v", got.Agent.Tools)
	}
	if got.Agent.ToolOutputs["call_read"] != "old contents" || got.Agent.ToolOutputs["call_write"] != "saved" {
		t.Fatalf("last pending output batch = %+v", got.Agent.ToolOutputs)
	}
	if !strings.Contains(got.Agent.Prompt.Text, "old contents") || !strings.Contains(got.Agent.Prompt.Text, "saved") {
		t.Fatalf("public OpenAI history no longer retains the caller's tool results: %s", got.Agent.Prompt.Text)
	}
}

func TestIncludedToolsAcceptShellAndPatchTypes(t *testing.T) {
	body := []byte(`{"model":"grok-4.7","input":[{"role":"user","content":"write the file"},{"type":"local_shell_call","call_id":"call_s","status":"completed","action":{"type":"exec","command":["echo","SHELL-HIST"]}},{"type":"local_shell_call_output","call_id":"call_s","output":"SHELL-HIST"},{"type":"apply_patch_call","call_id":"call_p","name":"apply_patch","input":"PATCH-HIST"},{"type":"apply_patch_call_output","call_id":"call_p","output":"applied"}],"tools":[{"type":"local_shell"},{"type":"shell"},{"type":"apply_patch"},{"type":"x_search"},{"type":"function","name":"write_file","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]}`)
	got, err := ParseInference(body, true, "grok-4.7")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tool := range got.Agent.Tools {
		names[tool.Name] = tool.Custom
	}
	if custom, ok := names["local_shell"]; !ok || custom {
		t.Fatalf("local_shell = present %v custom %v tools=%+v", ok, custom, got.Agent.Tools)
	}
	if _, ok := names["shell"]; !ok {
		t.Fatalf("shell missing: %+v", got.Agent.Tools)
	}
	var apply ClientTool
	for _, tool := range got.Agent.Tools {
		if tool.Name == "apply_patch" {
			apply = tool
		}
	}
	if apply.Kind != "apply_patch" || apply.Custom {
		t.Fatalf("apply_patch = %+v", apply)
	}
	if got.Agent.ToolKinds["local_shell"] != "local_shell" || got.Agent.ToolKinds["shell"] != "shell" || got.Agent.ToolKinds["apply_patch"] != "apply_patch" {
		t.Fatalf("kinds = %+v", got.Agent.ToolKinds)
	}
	if _, ok := names["write_file"]; !ok {
		t.Fatalf("write_file missing: %+v", got.Agent.Tools)
	}
	if _, ok := names["x_search"]; ok {
		t.Fatal("x_search should stay on the server side and not be returned to the client")
	}
	prompt := got.Agent.Prompt.Text
	for _, want := range []string{"SHELL-HIST", "PATCH-HIST", "applied", "call_s", "call_p"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %s: %s", want, prompt)
		}
	}
}

func TestShellCallHistoryKeepsItsName(t *testing.T) {
	body := []byte(`{"model":"grok-4.7","input":[{"type":"shell_call","call_id":"call_hist","action":{"commands":["echo SHELL-HIST"]}},{"type":"shell_call_output","call_id":"call_hist","output":"ok"}],"tools":[{"type":"shell"}]}`)
	got, err := ParseInference(body, true, "grok-4.7")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Agent.Prompt.Text, "tool_call shell ") || strings.Contains(got.Agent.Prompt.Text, "tool_call local_shell") {
		t.Fatalf("shell history = %s", got.Agent.Prompt.Text)
	}
}

func TestAgentHistoryAllowsEmptyToolText(t *testing.T) {
	body := []byte(`{"model":"grok-4.7","messages":[` +
		`{"role":"user","content":"analyze the project"},` +
		`{"role":"assistant","content":"","tool_calls":[{"id":"call_list","type":"function","function":{"name":"list","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"call_list","content":""},` +
		`{"role":"assistant","content":[{"type":"text","text":""}],"tool_calls":[{"id":"call_search","type":"function","function":{"name":"search","arguments":"{\"q\":\"main\"}"}}]},` +
		`{"role":"tool","tool_call_id":"call_search","content":null},` +
		`{"role":"tool","tool_call_id":"call_obj","content":{"stdout":"OBJECT-OUT","stderr":"","cache_control":{"type":"ephemeral"}}},` +
		`{"role":"tool","tool_call_id":"call_read","content":[]}` +
		`],"tools":[{"type":"function","function":{"name":"list","parameters":{"type":"object"}}},{"type":"function","function":{"name":"search","parameters":{"type":"object"}}},{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}]}`)
	got, err := ParseInference(body, false, "grok-4.7")
	if err != nil {
		t.Fatal(err)
	}
	prompt := got.Agent.Prompt.Text
	for _, want := range []string{"call_list", "call_search", "TOOL id=call_read"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %s: %s", want, prompt)
		}
	}

	emptyUser := []byte(`{"model":"grok-4.7","messages":[{"role":"user","content":""},{"role":"user","content":"hi"}]}`)
	got, err = ParseInference(emptyUser, false, "grok-4.7")
	if err != nil {
		t.Fatalf("empty user message in a longer history = %v", err)
	}
	if !strings.Contains(got.Agent.Prompt.Text, "hi") {
		t.Fatalf("prompt = %s", got.Agent.Prompt.Text)
	}

	if _, err := ParseInference([]byte(`{"model":"grok-4.7","messages":[{"role":"user","content":""}]}`), false, "grok-4.7"); err == nil {
		t.Fatal("a request with no usable text must still fail")
	}
}

func TestOpenAIExtraMissingAndEmptyFieldsAreCompatible(t *testing.T) {
	body := []byte(`{"model":"grok-4.7","messages":[` +
		`{"role":"user","content":[{"type":"text","text":"analyze the project","cache_control":{"type":"ephemeral"},"annotations":[]}],"name":null},` +
		`{"role":"assistant","content":"","reasoning_content":"list the files","tool_calls":[{"id":"call_list","type":"function","function":{"name":"list","arguments":{"path":"."}}}]},` +
		`{"role":"tool","tool_call_id":"call_list","content":[{"type":"text","text":"","cache_control":{"type":"ephemeral"}}]},` +
		`{"content":null},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"search next"},{"type":"text","text":null}],"tool_calls":[{"id":"call_search","call_id":"call_search","name":"search","arguments":{}}]},` +
		`{"role":"tool","tool_call_id":"call_search","content":null},` +
		`{"role":"tool","tool_call_id":"call_obj","content":{"stdout":"OBJECT-OUT","stderr":"","cache_control":{"type":"ephemeral"}}},` +
		`{"role":"user","content":{"type":"text","text":"continue","annotations":[{"type":"file"}]}},` +
		`{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,YQ==","detail":"high"},"detail":"high"},{"type":"input_image","image_url":"data:image/jpeg;base64,Yg==","detail":"low"},{"type":"refusal","refusal":""}]}` +
		`],"tools":[null,{"type":"function","function":{"name":"list","parameters":[],"strict":true}},{"type":"function","function":{"name":"search"}},{"type":"web_search_20250305"}]}`)
	got, err := ParseInference(body, false, "grok-4.7")
	if err != nil {
		t.Fatal(err)
	}
	prompt := got.Agent.Prompt.Text
	for _, want := range []string{"analyze the project", "call_list", "{\"path\":\".\"}", "call_search", "OBJECT-OUT", "continue", "[image 1]", "[image 2]"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %s: %s", want, prompt)
		}
	}
	if len(got.Agent.Prompt.Images) != 2 {
		t.Fatalf("images = %+v", got.Agent.Prompt.Images)
	}
	if strings.Contains(prompt, "list the files") || strings.Contains(prompt, "search next") {
		t.Fatal("assistant's past reasoning was promoted into the new SDK prompt")
	}
	if len(got.Agent.Tools) != 2 {
		t.Fatalf("tools = %+v", got.Agent.Tools)
	}

	responses := []byte(`{"model":"grok-4.7","input":[` +
		`{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"looked around"}],"encrypted_content":"secret"},` +
		`{"type":"item_reference","id":"item_1"},` +
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"hi","annotations":[],"logprobs":[]},{"type":"output_text","text":"","logprobs":[]}]},` +
		`{"type":"function_call","call_id":"call_9","name":"write_file","arguments":{"path":"a.txt"}},` +
		`{"type":"function_call_output","call_id":"call_9","output":""}` +
		`],"tools":[{"type":"function","name":"write_file","parameters":{"type":"object"}}]}`)
	got, err = ParseInference(responses, true, "grok-4.7")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got.Agent.Prompt.Text, "looked around") || !strings.Contains(got.Agent.Prompt.Text, "hi") || !strings.Contains(got.Agent.Prompt.Text, "call_9") {
		t.Fatalf("responses prompt = %s", got.Agent.Prompt.Text)
	}
	if strings.Contains(got.Agent.Prompt.Text, "secret") {
		t.Fatalf("encrypted reasoning leaked: %s", got.Agent.Prompt.Text)
	}
	if strings.Contains(prompt, "ephemeral") {
		t.Fatalf("cache_control leaked into the prompt: %s", prompt)
	}
}

func TestNullWrongAndMissingFieldsStillParse(t *testing.T) {
	body := []byte(`{"model":"grok-4.7","stream":null,"store":null,"user":null,"instructions":null,"n":"1","metadata":null,"stream_options":{"include_usage":"true"},"messages":{"role":"user","name":null,"content":"hi","tool_calls":null},"tools":null}`)
	got, err := ParseInference(body, false, "grok-4.7")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Agent.Prompt.Text, "hi") || !got.IncludeUsage || got.Stream {
		t.Fatalf("parsed = stream %v usage %v prompt %s", got.Stream, got.IncludeUsage, got.Agent.Prompt.Text)
	}

	if _, err := ParseInference([]byte(`{"model":"grok-4.7","n":"2","messages":[{"role":"user","content":"hi"}]}`), false, "grok-4.7"); err == nil || !strings.Contains(err.Error(), "n=1") {
		t.Fatalf("n as string = %v", err)
	}
	if _, err := ParseInference([]byte(`{"model":"grok-4.7","store":"true","messages":[{"role":"user","content":"hi"}]}`), false, "grok-4.7"); err == nil || !strings.Contains(err.Error(), "stored") {
		t.Fatalf("store as string = %v", err)
	}
	if _, err := ParseInference([]byte(`{"model":null,"messages":[{"role":"user","content":"hi"}]}`), false, ""); err == nil || !strings.Contains(err.Error(), "model is required") {
		t.Fatalf("null model = %v", err)
	}

	responses := []byte(`{"model":"grok-4.7","input":{"role":"user","content":[{"type":"input_text","text":"oak","logprobs":null}]},"stream":"false","tools":{"type":"function","name":"write_file","parameters":[]}}`)
	got, err = ParseInference(responses, true, "grok-4.7")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got.Agent.Prompt.Text, "oak") || len(got.Agent.Tools) != 1 {
		t.Fatalf("responses = tools %+v prompt %s", got.Agent.Tools, got.Agent.Prompt.Text)
	}
}
