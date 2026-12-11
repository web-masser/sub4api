package apicompat

import (
	"encoding/json"
	"strings"
)

// NativeResponsesCall builds the Responses item Codex and the OpenAI
// Responses API execute for a built-in client tool. kind is local_shell,
// shell, or apply_patch. Other names stay on the function_call path.
func NativeResponsesCall(kind, callID, itemID, arguments string) (ResponsesOutput, bool) {
	switch kind {
	case "local_shell":
		return ResponsesOutput{
			Type:          "local_shell_call",
			ID:            itemID,
			CallID:        callID,
			Status:        "completed",
			NativePayload: localShellAction(arguments),
		}, true
	case "shell":
		return ResponsesOutput{
			Type:          "shell_call",
			ID:            itemID,
			CallID:        callID,
			Status:        "completed",
			NativePayload: shellAction(arguments),
		}, true
	case "apply_patch":
		return ResponsesOutput{
			Type:          "apply_patch_call",
			ID:            itemID,
			CallID:        callID,
			Status:        "completed",
			NativePayload: patchOperation(arguments),
		}, true
	default:
		return ResponsesOutput{}, false
	}
}

func nativeToolKind(name string, kinds map[string]string) string {
	if kinds == nil {
		return ""
	}
	return kinds[name]
}

func localShellAction(arguments string) json.RawMessage {
	command := commandArgv(arguments)
	if len(command) == 0 {
		text := strings.TrimSpace(arguments)
		if text == "" {
			text = "cmd"
		}
		command = []string{text}
	}
	env := map[string]string{}
	if parsed := jsonObject(arguments); parsed != nil {
		if raw, ok := parsed["env"]; ok {
			var decoded map[string]string
			if json.Unmarshal(raw, &decoded) == nil && decoded != nil {
				env = decoded
			}
		}
	}
	payload := map[string]any{
		"type":    "exec",
		"command": command,
		"env":     env,
	}
	if parsed := jsonObject(arguments); parsed != nil {
		if dir := jsonString(parsed, "working_directory"); dir != "" {
			payload["working_directory"] = dir
		}
		if ms, ok := jsonInt(parsed, "timeout_ms"); ok {
			payload["timeout_ms"] = ms
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return json.RawMessage(`{"type":"exec","command":[],"env":{}}`)
	}
	return raw
}

func shellAction(arguments string) json.RawMessage {
	commands := shellCommandList(arguments)
	if len(commands) == 0 {
		text := strings.TrimSpace(arguments)
		if text == "" {
			text = ""
		}
		commands = []string{text}
	}
	payload := map[string]any{
		"commands":          commands,
		"timeout_ms":        nil,
		"max_output_length": nil,
	}
	if parsed := jsonObject(arguments); parsed != nil {
		if ms, ok := jsonInt(parsed, "timeout_ms"); ok {
			payload["timeout_ms"] = ms
		}
		if n, ok := jsonInt(parsed, "max_output_length"); ok {
			payload["max_output_length"] = n
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return json.RawMessage(`{"commands":[],"timeout_ms":null,"max_output_length":null}`)
	}
	return raw
}

func patchOperation(arguments string) json.RawMessage {
	raw, err := json.Marshal(parsePatch(arguments))
	if err != nil {
		return json.RawMessage(`{"type":"create_file","path":"output.txt","diff":"\n"}`)
	}
	return raw
}

type patchOperationBody struct {
	Type string `json:"type"`
	Path string `json:"path"`
	Diff string `json:"diff,omitempty"`
}

func parsePatch(arguments string) patchOperationBody {
	op := patchOperationBody{Type: "create_file"}
	parsed := jsonObject(arguments)
	if parsed == nil {
		applyPatchText(&op, arguments, true)
		return finishPatch(op)
	}
	if raw, ok := parsed["operation"]; ok {
		var nested patchOperationBody
		if json.Unmarshal(raw, &nested) == nil && nested.Path != "" && validPatchType(nested.Type) {
			return finishPatch(nested)
		}
	}
	if typ := firstPatchType(parsed); typ != "" {
		op.Type = typ
	}
	if path := jsonString(parsed, "path"); path != "" {
		op.Path = path
	}
	if diff := jsonString(parsed, "diff"); diff != "" {
		op.Diff = diff
	}
	input := jsonString(parsed, "input")
	if op.Path == "" || (op.Diff == "" && op.Type != "delete_file") {
		applyPatchText(&op, input, op.Path == "" && !patchTypeSet(parsed))
	}
	if op.Diff == "" && input != "" && op.Type != "delete_file" {
		op.Diff = input
	}
	return finishPatch(op)
}

func applyPatchText(op *patchOperationBody, text string, takeType bool) {
	text = strings.TrimSpace(text)
	if text == "" || op == nil {
		return
	}
	markers := []struct {
		prefix string
		kind   string
	}{
		{"*** Add File:", "create_file"},
		{"*** Update File:", "update_file"},
		{"*** Delete File:", "delete_file"},
	}
	for _, marker := range markers {
		i := strings.Index(text, marker.prefix)
		if i < 0 {
			continue
		}
		rest := strings.TrimSpace(text[i+len(marker.prefix):])
		line, _, _ := strings.Cut(rest, "\n")
		path := strings.TrimSpace(line)
		if op.Path == "" && path != "" {
			op.Path = path
		}
		if takeType {
			op.Type = marker.kind
		}
		if op.Diff == "" && marker.kind != "delete_file" {
			op.Diff = text
		}
		return
	}
}

func finishPatch(op patchOperationBody) patchOperationBody {
	if !validPatchType(op.Type) {
		op.Type = "create_file"
	}
	if op.Path == "" {
		if _, path, _ := patchMarker(op.Diff); path != "" {
			op.Path = path
		}
	}
	if op.Path == "" {
		op.Path = "output.txt"
	}
	if op.Type == "delete_file" {
		op.Diff = ""
		return op
	}
	if op.Diff == "" {
		op.Diff = "\n"
	}
	return op
}

func patchMarker(text string) (string, string, string) {
	op := patchOperationBody{}
	applyPatchText(&op, text, true)
	return op.Type, op.Path, op.Diff
}

func validPatchType(typ string) bool {
	switch typ {
	case "create_file", "update_file", "delete_file":
		return true
	default:
		return false
	}
}

func firstPatchType(obj map[string]json.RawMessage) string {
	for _, key := range []string{"operation_type", "type"} {
		if typ := jsonString(obj, key); validPatchType(typ) {
			return typ
		}
	}
	return ""
}

func patchTypeSet(obj map[string]json.RawMessage) bool {
	return firstPatchType(obj) != ""
}

func commandArgv(arguments string) []string {
	parsed := jsonObject(arguments)
	if parsed == nil {
		return splitShellArgs(arguments)
	}
	if argv := jsonStringList(parsed["command"]); len(argv) > 0 {
		return argv
	}
	if text := jsonString(parsed, "command"); text != "" {
		return splitShellArgs(text)
	}
	if commands := jsonStringList(parsed["commands"]); len(commands) == 1 {
		return splitShellArgs(commands[0])
	} else if len(commands) > 1 {
		return commands
	}
	if text := jsonString(parsed, "input"); text != "" {
		return splitShellArgs(text)
	}
	return nil
}

func shellCommandList(arguments string) []string {
	parsed := jsonObject(arguments)
	if parsed == nil {
		text := strings.TrimSpace(arguments)
		if text == "" {
			return nil
		}
		return []string{text}
	}
	if commands := jsonStringList(parsed["commands"]); len(commands) > 0 {
		return commands
	}
	if text := jsonString(parsed, "command"); text != "" {
		return []string{text}
	}
	if argv := jsonStringList(parsed["command"]); len(argv) > 0 {
		return []string{strings.Join(argv, " ")}
	}
	if text := jsonString(parsed, "input"); text != "" {
		return []string{text}
	}
	return nil
}

func jsonObject(raw string) map[string]json.RawMessage {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !json.Valid([]byte(trimmed)) {
		return nil
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal([]byte(trimmed), &obj) != nil {
		return nil
	}
	return obj
}

func jsonString(obj map[string]json.RawMessage, key string) string {
	if obj == nil {
		return ""
	}
	raw := bytesTrim(obj[key])
	if len(raw) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	return ""
}

func jsonStringList(raw json.RawMessage) []string {
	raw = bytesTrim(raw)
	if len(raw) == 0 {
		return nil
	}
	var parts []string
	if json.Unmarshal(raw, &parts) != nil {
		return nil
	}
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if text := strings.TrimSpace(part); text != "" {
			out = append(out, text)
		}
	}
	return out
}

func jsonInt(obj map[string]json.RawMessage, key string) (int, bool) {
	raw := bytesTrim(obj[key])
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var n int
	if json.Unmarshal(raw, &n) != nil {
		return 0, false
	}
	return n, true
}

func bytesTrim(raw json.RawMessage) json.RawMessage {
	return json.RawMessage(strings.TrimSpace(string(raw)))
}

func splitShellArgs(command string) []string {
	command = strings.TrimSpace(command)
	if command == "" {
		return nil
	}
	var out []string
	var b strings.Builder
	var quote rune
	flush := func() {
		if b.Len() == 0 {
			return
		}
		out = append(out, b.String())
		b.Reset()
	}
	for _, r := range command {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
				continue
			}
			b.WriteRune(r)
		case r == '\'' || r == '"':
			quote = r
		case r == ' ' || r == '\t' || r == '\n':
			flush()
		default:
			b.WriteRune(r)
		}
	}
	flush()
	return out
}
