package cursorcloud

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"sort"
	"strings"
)

// errEmptyContent marks a message whose text is missing or only whitespace.
// errSkipEmpty means the turn contributes nothing usable. A long agent history
// often contains empty user text, empty reasoning items, or blank tool parts;
// those turns are dropped instead of failing the whole request.
var (
	errEmptyContent = errors.New("empty content")
	errSkipEmpty    = errors.New("skip empty message")
)

// Inference is the subset of the two OpenAI request formats that has a Cursor equivalent.
// Standard Chat Completions and Responses fields are accepted; Cursor has no sampling or
// token-limit equivalents, so those values are ignored and never forwarded. Privileged
// Cursor-native fields are rejected rather than passed through to the Agents API.
type Inference struct {
	Stream, IncludeUsage bool
	Agent                CreateAgentRequest
	// CurrentUserPrompt is empty on assistant/tool continuations. It contains
	// only the final user's content, never the flattened conversation.
	CurrentUserPrompt Prompt `json:"-"`
}

type message struct {
	Type             string          `json:"type"`
	ID               string          `json:"id"`
	Status           string          `json:"status"`
	Role             string          `json:"role"`
	Name             string          `json:"name"`
	Content          json.RawMessage `json:"content"`
	ToolCallID       string          `json:"tool_call_id"`
	CallID           string          `json:"call_id"`
	Arguments        json.RawMessage `json:"arguments"`
	Output           json.RawMessage `json:"output"`
	Input            json.RawMessage `json:"input"`
	Action           json.RawMessage `json:"action"`
	Namespace        string          `json:"namespace"`
	Operation        json.RawMessage `json:"operation"`
	ToolCalls        []toolCallWire  `json:"tool_calls"`
	Refusal          json.RawMessage `json:"refusal"`
	Reasoning        json.RawMessage `json:"reasoning"`
	ReasoningContent json.RawMessage `json:"reasoning_content"`
	Summary          json.RawMessage `json:"summary"`
}
type toolCallWire struct {
	Index     *int            `json:"index"`
	ID        string          `json:"id"`
	CallID    string          `json:"call_id"`
	Type      string          `json:"type"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Function  struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}
type wireRequest struct {
	Model         string          `json:"model"`
	Messages      []message       `json:"messages"`
	Input         json.RawMessage `json:"input"`
	Instructions  string          `json:"instructions"`
	Stream        bool            `json:"stream"`
	StreamOptions *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
	N          *int              `json:"n"`
	Store      bool              `json:"store"`
	Tools      []json.RawMessage `json:"tools"`
	ToolChoice json.RawMessage   `json:"tool_choice"`
	Parallel   bool              `json:"parallel_tool_calls"`
	Metadata   map[string]any    `json:"metadata"` // local annotations, not sent to the shared upstream
	User       string            `json:"user"`
	Cursor     *struct {
		Params []ModelParam `json:"model_params"`
	} `json:"cursor"`
}

// decodeOpenAIInference accepts both OpenAI wire formats, including ordinary sampling
// fields such as max_tokens / max_output_tokens. Extra OpenAI or SDK keys are ignored
// because CreateAgentRequest is built explicitly and cannot carry them upstream.
func decodeOpenAIInference(b []byte, out *wireRequest) error {
	normalized, err := normalizeInferenceJSON(b)
	if err != nil {
		return err
	}
	b = normalized
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err != nil {
		return err
	}
	for k := range keys {
		if blockedInferenceField(k) {
			return fmt.Errorf("json: unknown field %q", k)
		}
	}
	if raw, ok := keys["cursor"]; ok {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
			var cursorKeys map[string]json.RawMessage
			if err := json.Unmarshal(raw, &cursorKeys); err != nil {
				return err
			}
			for k := range cursorKeys {
				if k != "model_params" {
					return fmt.Errorf("json: unknown field %q", k)
				}
			}
		}
	}
	d := json.NewDecoder(bytes.NewReader(b))
	if err := d.Decode(out); err != nil {
		return err
	}
	if d.Decode(new(json.RawMessage)) != io.EOF {
		return errors.New("expected one JSON value")
	}
	return nil
}

func blockedInferenceField(name string) bool {
	switch name {
	case "agentId", "agent_id", "repos", "env", "mcpServers", "mcp_servers", "previous_response_id":
		return true
	default:
		return false
	}
}

func ParseInference(body []byte, responses bool, mappedModel string) (*Inference, error) {
	var w wireRequest
	if err := decodeOpenAIInference(body, &w); err != nil {
		return nil, fmt.Errorf("invalid or unsupported Cursor request: %w", err)
	}
	if strings.TrimSpace(w.Model) == "" {
		return nil, errors.New("model is required")
	}
	if w.N != nil && *w.N != 1 {
		return nil, errors.New("Cursor only supports n=1")
	}
	if w.Store {
		return nil, errors.New("Cursor does not support stored OpenAI responses")
	}
	modelForTools := mappedModel
	if strings.TrimSpace(modelForTools) == "" {
		modelForTools = w.Model
	}
	allowTools := IncludedModel(modelForTools) || IncludedModel(w.Model)
	tools, toolChoice, err := parseClientTools(w.Tools, w.ToolChoice)
	if err != nil {
		return nil, err
	}
	if !allowTools && (len(tools) > 0 || (toolChoice != "" && toolChoice != "none")) {
		return nil, errors.New("Cursor does not support client tools or tool selection")
	}
	if !allowTools {
		tools = nil
		toolChoice = ""
	}
	messages := w.Messages
	if responses || (w.Input != nil && messages == nil) { // Responses-shaped input is also accepted on the Chat URL
		if messages != nil {
			return nil, errors.New("expected Responses input, not messages")
		}
		input := bytes.TrimSpace(w.Input)
		if len(input) == 0 || bytes.Equal(input, []byte("null")) {
			return nil, errors.New("expected non-null Responses input")
		}
		if input[0] == '"' {
			messages = []message{{Role: "user", Content: input}}
		} else if err := json.Unmarshal(input, &messages); err != nil {
			return nil, fmt.Errorf("unsupported Responses input: %w", err)
		}
	} else if w.Input != nil {
		return nil, errors.New("cannot combine messages and input")
	}
	if len(messages) == 0 {
		return nil, errors.New("at least one input message is required")
	}
	if w.Instructions != "" {
		raw, _ := json.Marshal(w.Instructions)
		messages = append([]message{{Role: "system", Content: raw}}, messages...)
	}
	p := Prompt{}
	var currentUser Prompt
	var lastUserDigest [32]byte
	var toolHistoryEnd int
	var text strings.Builder
	emitted := false
	for i, m := range messages {
		start := text.Len()
		if (m.Type == "" || m.Type == "message") && strings.TrimSpace(m.Role) == "" {
			switch {
			case firstID(m.ToolCallID, m.CallID) != "":
				m.Role = "tool"
			case len(m.ToolCalls) > 0:
				m.Role = "assistant"
			default:
				m.Role = "user"
			}
		}
		var current *Prompt
		if allowTools && responses {
			switch m.Type {
			case "function_call", "custom_tool_call", "apply_patch_call", "shell_call", "local_shell_call":
				toolHistoryEnd = start
			case "", "message":
				if m.Role == "assistant" && len(m.ToolCalls) > 0 {
					toolHistoryEnd = start
				}
			}
		}
		if i == len(messages)-1 {
			current = &currentUser
		}
		if err := appendTurn(&text, &p, i, m, allowTools, emitted, current); err != nil {
			if errors.Is(err, errSkipEmpty) {
				continue
			}
			return nil, err
		}
		emitted = true
		if allowTools && (m.Type == "" || m.Type == "message") && m.Role == "user" {
			// Hash the structured turn only. A refreshed system message can
			// move it, and tool output can itself contain a "USER:" label.
			turn := strings.TrimPrefix(text.String()[start:], "\n\n")
			lastUserDigest = sha256.Sum256([]byte(strings.ReplaceAll(turn, "\r\n", "\n")))
		}
	}
	p.Text = text.String()
	if allowTools {
		for _, image := range p.Images {
			if image.URL != "" {
				return nil, errors.New("included channel requires inline image data; HTTP image URLs are not supported by the local SDK")
			}
		}
	}
	if strings.TrimSpace(p.Text) == "" && len(p.Images) == 0 {
		return nil, errors.New("at least one input message is required")
	}
	result := &Inference{Stream: w.Stream, IncludeUsage: w.StreamOptions != nil && w.StreamOptions.IncludeUsage, Agent: CreateAgentRequest{Prompt: p}, CurrentUserPrompt: currentUser}
	if mappedModel == "" {
		mappedModel = w.Model
	}
	if mappedModel != DefaultModel {
		result.Agent.Model = &ModelSelection{ID: mappedModel}
	}
	if allowTools {
		result.Agent.Responses = responses
		result.Agent.LastUserDigest = lastUserDigest
		result.Agent.ParallelToolCalls = w.Parallel
		result.Agent.Tools = tools
		// A pending SDK callback can only be resumed by a tool-output turn.
		// A later user message must remain a new user turn, not a tool result.
		calls, tail := pendingToolTail(messages)
		for _, m := range tail {
			id, value := toolOutput(m)
			if id == "" {
				continue // metadata or an interleaved assistant call
			}
			// A tool may finish successfully without text (e.g. an edit).
			// Preserve its ID even if the client serializes the result as null.
			if result.Agent.ToolOutputs == nil {
				result.Agent.ToolOutputs = make(map[string]string)
			}
			if _, dup := result.Agent.ToolOutputs[id]; dup {
				return nil, errors.New("duplicate tool output for the same call_id")
			}
			result.Agent.ToolOutputs[id] = rawJSONText(value)
		}
		if len(result.Agent.ToolOutputs) > 0 {
			result.Agent.ToolOutputCalls = calls
			result.Agent.ToolHistoryEnd = toolHistoryEnd
			result.Agent.HasUserHistory = lastUserDigest != [32]byte{}
		}
		result.Agent.ToolChoice = toolChoice
		result.Agent.DisableLocalTools = toolChoice == "none"
		for _, tool := range tools {
			if tool.Custom {
				if result.Agent.CustomNames == nil {
					result.Agent.CustomNames = map[string]bool{}
				}
				result.Agent.CustomNames[tool.Name] = true
			} else if tool.Name != "" {
				if result.Agent.FunctionNames == nil {
					result.Agent.FunctionNames = map[string]bool{}
				}
				result.Agent.FunctionNames[tool.Name] = true
			}
			if tool.Namespace != "" {
				if result.Agent.NamespaceTools == nil {
					result.Agent.NamespaceTools = map[string]ToolNamespace{}
				}
				result.Agent.NamespaceTools[tool.Name] = ToolNamespace{Namespace: tool.Namespace, Name: tool.BareName}
			}
			if tool.Kind != "" {
				if result.Agent.ToolKinds == nil {
					result.Agent.ToolKinds = map[string]string{}
				}
				result.Agent.ToolKinds[tool.Name] = tool.Kind
			}
		}
	}
	if w.Cursor != nil && len(w.Cursor.Params) > 0 {
		if result.Agent.Model == nil {
			return nil, errors.New("cursor.model_params requires an explicit model")
		}
		seen := map[string]bool{}
		for _, param := range w.Cursor.Params {
			id := strings.TrimSpace(param.ID)
			if id == "" || id != param.ID || strings.TrimSpace(param.Value) == "" || seen[id] {
				return nil, errors.New("invalid or duplicate cursor.model_params entry")
			}
			seen[id] = true
		}
		result.Agent.Model.Params = w.Cursor.Params
	}
	return result, nil
}

// Recover only from the current assistant turn. An old invocation elsewhere
// in the transcript cannot stand in for a missing call in the latest batch.
func precedingToolCalls(history []message) []ToolCall {
	var calls []ToolCall
	for i := len(history) - 1; i >= 0; i-- {
		m := history[i]
		switch m.Type {
		case "reasoning":
			continue
		case "function_call", "custom_tool_call", "apply_patch_call", "shell_call", "local_shell_call":
			name := strings.TrimSpace(m.Name)
			if name == "" {
				name = strings.TrimSuffix(m.Type, "_call")
			}
			if ns := strings.TrimSpace(m.Namespace); ns != "" {
				name = flattenToolName(ns, name)
			}
			var args string
			switch m.Type {
			case "function_call":
				args = responseFunctionArguments(m)
			case "custom_tool_call":
				raw, _ := json.Marshal(map[string]string{"input": customCallText(m)})
				args = string(raw)
			case "local_shell_call", "shell_call":
				args = string(m.Action)
			case "apply_patch_call":
				args = string(m.Operation)
			}
			calls = append(calls, ToolCall{ID: firstID(m.CallID, m.ToolCallID, m.ID), Name: name, Arguments: args})
		case "", "message":
			if m.Role != "assistant" && !(m.Role == "" && len(m.ToolCalls) > 0) {
				return calls
			}
			for _, c := range m.ToolCalls {
				args := c.Function.Arguments
				if len(args) == 0 {
					args = c.Arguments
				}
				calls = append(calls, ToolCall{ID: firstID(c.ID, c.CallID), Name: firstID(c.Function.Name, c.Name), Arguments: callArguments(args)})
			}
		default:
			return calls
		}
	}
	return calls
}

func toolOutput(m message) (string, json.RawMessage) {
	switch m.Type {
	case "function_call_output", "custom_tool_call_output", "local_shell_call_output", "shell_call_output", "apply_patch_call_output":
		return firstID(m.CallID, m.ToolCallID), m.Output
	case "", "message":
		if m.Role == "tool" || m.Role == "function" || m.Role == "" {
			return firstID(m.ToolCallID, m.CallID), m.Content
		}
	}
	return "", nil
}

func toolMetadata(m message) bool {
	if m.Type == "reasoning" {
		return true
	}
	if (m.Type != "" && m.Type != "message") || m.Role != "assistant" || len(m.ToolCalls) != 0 {
		return false
	}
	if len(m.Refusal) != 0 && !bytes.Equal(bytes.TrimSpace(m.Refusal), []byte("null")) {
		return false
	}
	switch string(bytes.TrimSpace(m.Content)) {
	case "", "null", `""`, "[]":
		return true
	}
	return false
}

// A,B,out-A,out-B and A,out-A,B,out-B can represent the same response,
// or the latter can be two independent turns. Only extend past an invocation
// when the calls carry the same per-response marker. Never search user text
// or merge earlier turns by tool name, adjacency or process ID.
func pendingToolTail(messages []message) ([]ToolCall, []message) {
	i := len(messages)
	var last string
	for i > 0 {
		m := messages[i-1]
		if id, _ := toolOutput(m); id != "" {
			if last == "" {
				last = id
			}
		} else if !toolMetadata(m) {
			break
		}
		i--
	}
	if last == "" {
		return nil, nil
	}
	group, _ := ParallelCallGroup(last)
	if group == "" {
		return precedingToolCalls(messages[:i]), messages[i:]
	}
	var calls []ToolCall
	for i > 0 {
		m := messages[i-1]
		if id, _ := toolOutput(m); id != "" {
			if prefix, _ := ParallelCallGroup(id); prefix != group {
				break
			}
		} else if !toolMetadata(m) {
			items := precedingToolCalls(messages[i-1 : i])
			if len(items) == 0 {
				break
			}
			for _, item := range items {
				if prefix, _ := ParallelCallGroup(item.ID); prefix != group {
					return calls, messages[i:]
				}
			}
			calls = append(calls, items...)
		}
		i--
	}
	return calls, messages[i:]
}

// PendingToolOutputCallIDs returns only the final tool-output batch of a
// complete Chat Completions or Responses history. Older output items are
// deliberately ignored so a stale callback in prior history cannot pin a new
// request to an account.
func PendingToolOutputCallIDs(body []byte, responses bool) ([]string, error) {
	// Admission needs only the history. Optional flags may be strings or
	// numbers until the forwarding path normalizes the OpenAI envelope.
	var w struct {
		Messages []message       `json:"messages"`
		Input    json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(body, &w); err != nil {
		return nil, err
	}
	messages := w.Messages
	if responses || (w.Input != nil && messages == nil) {
		input := bytes.TrimSpace(w.Input)
		if len(input) == 0 || input[0] == '"' {
			return nil, nil
		}
		if err := json.Unmarshal(input, &messages); err != nil {
			return nil, err
		}
	}
	_, tail := pendingToolTail(messages)
	var ids []string
	for _, m := range tail {
		if id, _ := toolOutput(m); id != "" {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func appendTurn(text *strings.Builder, p *Prompt, i int, m message, allowTools bool, leading bool, current *Prompt) error {
	switch m.Type {
	case "", "message":
	case "reasoning":
		// An SDK Send accepts a user message, not a reasoning-history item.
		// Do not turn a previous model's notes into new prompt instructions.
		if allowTools {
			return errSkipEmpty
		}
		return fmt.Errorf("input[%d]: only message items are supported", i)
	case "function_call":
		if !allowTools {
			return fmt.Errorf("input[%d]: only message items are supported", i)
		}
		if leading {
			text.WriteString("\n\n")
		}
		fmt.Fprintf(text, "ASSISTANT:\ntool_call %s id=%s arguments=%s", strings.TrimSpace(m.Name), firstID(m.CallID, m.ToolCallID, m.ID), responseFunctionArguments(m))
		return nil
	case "function_call_output", "custom_tool_call_output", "local_shell_call_output", "shell_call_output", "apply_patch_call_output":
		if !allowTools {
			return fmt.Errorf("input[%d]: only message items are supported", i)
		}
		if leading {
			text.WriteString("\n\n")
		}
		fmt.Fprintf(text, "TOOL id=%s:\n%s", firstID(m.CallID, m.ToolCallID), rawJSONText(m.Output))
		return nil
	case "custom_tool_call":
		if !allowTools {
			return fmt.Errorf("input[%d]: only message items are supported", i)
		}
		if leading {
			text.WriteString("\n\n")
		}
		input := customCallText(m)
		encoded, _ := json.Marshal(map[string]string{"input": input})
		fmt.Fprintf(text, "ASSISTANT:\ntool_call %s id=%s arguments=%s", strings.TrimSpace(m.Name), firstID(m.CallID, m.ToolCallID, m.ID), encoded)
		return nil
	case "apply_patch_call":
		if !allowTools {
			return fmt.Errorf("input[%d]: only message items are supported", i)
		}
		if leading {
			text.WriteString("\n\n")
		}
		patch := rawJSONText(m.Input)
		if patch == "" {
			patch = rawJSONText(m.Arguments)
		}
		if patch == "" {
			patch = rawJSONText(m.Operation)
		}
		if patch == "" {
			patch = rawJSONText(m.Action)
		}
		name := strings.TrimSpace(m.Name)
		if name == "" {
			name = "apply_patch"
		}
		encoded, _ := json.Marshal(map[string]string{"input": patch})
		fmt.Fprintf(text, "ASSISTANT:\ntool_call %s id=%s arguments=%s", name, firstID(m.CallID, m.ToolCallID, m.ID), encoded)
		return nil
	case "local_shell_call", "shell_call":
		if !allowTools {
			return fmt.Errorf("input[%d]: only message items are supported", i)
		}
		if leading {
			text.WriteString("\n\n")
		}
		name := strings.TrimSpace(m.Name)
		if name == "" {
			if m.Type == "shell_call" {
				name = "shell"
			} else {
				name = "local_shell"
			}
		}
		encoded, _ := json.Marshal(map[string]string{"command": shellCommandText(m)})
		fmt.Fprintf(text, "ASSISTANT:\ntool_call %s id=%s arguments=%s", name, firstID(m.CallID, m.ToolCallID, m.ID), encoded)
		return nil
	default:
		note, err := looseItemText(p, m)
		if err != nil {
			return fmt.Errorf("input[%d]: %w", i, err)
		}
		if strings.TrimSpace(note) == "" {
			return errSkipEmpty
		}
		if leading {
			text.WriteString("\n\n")
		}
		fmt.Fprintf(text, "ASSISTANT:\n%s", note)
		return nil
	}
	switch m.Role {
	case "user", "assistant", "system", "developer":
	case "tool", "function":
		if !allowTools {
			return fmt.Errorf("message %d: unsupported or missing role", i)
		}
	default:
		return fmt.Errorf("message %d: unsupported or missing role", i)
	}
	var body strings.Builder
	firstImage := len(p.Images)
	contentEmpty := len(bytes.TrimSpace(m.Content)) == 0 || bytes.Equal(bytes.TrimSpace(m.Content), []byte("null"))
	if !contentEmpty {
		if err := appendContent(&body, p, m); err != nil && !errors.Is(err, errEmptyContent) {
			if !messageMayOmitText(m) {
				return fmt.Errorf("%s: %w", messageLabel(i, m), err)
			}
			body.Reset()
		}
	}
	if current != nil && m.Role == "user" {
		current.Text = strings.TrimSpace(body.String())
		current.Images = p.Images[firstImage:]
	}
	var extra string
	if allowTools {
		extra = optionalText(m.Refusal)
	} else {
		extra = optionalMessageText(m.ReasoningContent, m.Reasoning, m.Refusal, m.Summary)
	}
	if strings.TrimSpace(extra) != "" {
		if body.Len() > 0 && !strings.HasSuffix(body.String(), "\n") {
			body.WriteByte('\n')
		}
		body.WriteString(extra)
	}
	hasBody := strings.TrimSpace(body.String()) != ""
	if !hasBody && len(m.ToolCalls) == 0 && !messageMayOmitText(m) {
		return errSkipEmpty
	}
	if leading {
		text.WriteString("\n\n")
	}
	if m.Role == "tool" || m.Role == "function" {
		text.WriteString("TOOL")
		if id := firstID(m.ToolCallID, m.CallID); id != "" {
			fmt.Fprintf(text, " id=%s", id)
		}
		if m.Name != "" {
			fmt.Fprintf(text, " (%s)", m.Name)
		}
		text.WriteString(":\n")
	} else {
		text.WriteString(strings.ToUpper(m.Role))
		if m.Name != "" {
			fmt.Fprintf(text, " (%s)", m.Name)
		}
		text.WriteString(":\n")
	}
	text.WriteString(body.String())
	for _, call := range m.ToolCalls {
		if !strings.HasSuffix(text.String(), "\n") {
			text.WriteByte('\n')
		}
		name := strings.TrimSpace(call.Function.Name)
		if name == "" {
			name = strings.TrimSpace(call.Name)
		}
		if name == "" {
			name = "function"
		}
		args := call.Function.Arguments
		if len(bytes.TrimSpace(args)) == 0 || bytes.Equal(bytes.TrimSpace(args), []byte("null")) {
			args = call.Arguments
		}
		fmt.Fprintf(text, "tool_call %s id=%s arguments=%s\n", name, firstID(call.ID, call.CallID), callArguments(args))
	}
	return nil
}

func shellCommandText(m message) string {
	raw := bytes.TrimSpace(m.Action)
	if len(raw) > 0 && raw[0] == '{' {
		var action struct {
			Command  json.RawMessage `json:"command"`
			Commands json.RawMessage `json:"commands"`
		}
		if json.Unmarshal(raw, &action) == nil {
			if command := commandRawText(action.Command); command != "" {
				return command
			}
			if command := commandRawText(action.Commands); command != "" {
				return command
			}
		}
	}
	if command := commandRawText(m.Arguments); command != "" {
		return command
	}
	return commandRawText(m.Input)
}

func commandRawText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	var parts []string
	if json.Unmarshal(raw, &parts) == nil {
		return strings.Join(parts, " ")
	}
	return string(raw)
}

func parseClientTools(rawTools []json.RawMessage, rawChoice json.RawMessage) ([]ClientTool, string, error) {
	choice := strings.TrimSpace(string(bytes.TrimSpace(rawChoice)))
	var mode string
	switch choice {
	case "", "null":
	case `"none"`, "none":
		mode = "none"
	case `"auto"`, "auto":
		mode = "auto"
	case `"required"`, "required":
		mode = "required"
	default:
		var spec struct {
			Type      string `json:"type"`
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
			Function  struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if err := json.Unmarshal(rawChoice, &spec); err != nil {
			return nil, "", errors.New("invalid tool_choice")
		}
		name := strings.TrimSpace(spec.Function.Name)
		if name == "" {
			name = strings.TrimSpace(spec.Name)
		}
		if name == "" {
			return nil, "", errors.New("invalid tool_choice")
		}
		if strings.TrimSpace(spec.Namespace) != "" {
			name = flattenToolName(strings.TrimSpace(spec.Namespace), name)
		}
		mode = "call:" + name
	}
	if len(rawTools) == 0 {
		if mode == "required" || strings.HasPrefix(mode, "call:") {
			return nil, "", errors.New("tool_choice requires at least one function tool")
		}
		return nil, mode, nil
	}
	tools := make([]ClientTool, 0, len(rawTools))
	seen := map[string]bool{}
	if err := appendDeclaredTools(&tools, seen, rawTools, ""); err != nil {
		return nil, "", err
	}
	if len(tools) == 0 {
		if mode == "required" || strings.HasPrefix(mode, "call:") {
			return nil, "", errors.New("tool_choice requires at least one function tool")
		}
		return nil, mode, nil
	}
	if name, named := strings.CutPrefix(mode, "call:"); named {
		for _, tool := range tools {
			if tool.Name == name {
				return []ClientTool{tool}, mode, nil
			}
		}
		return nil, "", errors.New("tool_choice names a function that was not provided")
	}
	if mode == "none" {
		return nil, mode, nil
	}
	return tools, mode, nil
}

func appendDeclaredTools(tools *[]ClientTool, seen map[string]bool, rawTools []json.RawMessage, parent string) error {
	for i, raw := range rawTools {
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
			continue
		}
		if raw[0] == '"' {
			var name string
			if err := json.Unmarshal(raw, &name); err != nil || strings.TrimSpace(name) == "" {
				return fmt.Errorf("tools[%d]: invalid tool name", i)
			}
			if err := addClientTool(tools, seen, customClientTool(strings.TrimSpace(name), "", nil, parent)); err != nil {
				return fmt.Errorf("tools[%d]: %w", i, err)
			}
			continue
		}
		var tool struct {
			Type        string          `json:"type"`
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
			Function    struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters"`
			} `json:"function"`
			Tools    []json.RawMessage `json:"tools"`
			Children []json.RawMessage `json:"children"`
		}
		if err := json.Unmarshal(raw, &tool); err != nil {
			return fmt.Errorf("tools[%d]: %w", i, err)
		}
		typ := strings.TrimSpace(tool.Type)
		if typ == "namespace" {
			namespace := strings.TrimSpace(tool.Name)
			if parent != "" {
				return fmt.Errorf("tools[%d]: nested namespaces are not supported", i)
			}
			if namespace == "" {
				return fmt.Errorf("tools[%d]: namespace requires a name", i)
			}
			children := tool.Tools
			if len(children) == 0 {
				children = tool.Children
			}
			if err := appendDeclaredTools(tools, seen, children, namespace); err != nil {
				return err
			}
			continue
		}
		if hostedClientTool(typ) {
			continue
		}
		name := strings.TrimSpace(tool.Function.Name)
		desc := tool.Function.Description
		params := bytes.TrimSpace(tool.Function.Parameters)
		if name == "" {
			name = strings.TrimSpace(tool.Name)
		}
		if desc == "" {
			desc = tool.Description
		}
		if len(params) == 0 || bytes.Equal(params, []byte("null")) {
			params = bytes.TrimSpace(tool.Parameters)
		}
		custom := typ == "custom"
		if typ == "" && name != "" {
			typ = "function"
		}
		if custom {
			if strings.TrimSpace(tool.Name) != "" {
				name = strings.TrimSpace(tool.Name)
			}
			if err := addClientTool(tools, seen, customClientTool(name, desc, params, parent)); err != nil {
				return fmt.Errorf("tools[%d]: %w", i, err)
			}
			continue
		}
		switch typ {
		case "local_shell", "shell":
			if name == "" {
				if typ == "shell" {
					name = "shell"
				} else {
					name = "local_shell"
				}
			}
			if len(params) == 0 || bytes.Equal(params, []byte("null")) || !json.Valid(params) || params[0] != '{' {
				if typ == "shell" {
					params = []byte(`{"type":"object","properties":{"commands":{"type":"array","items":{"type":"string"}}},"required":["commands"]}`)
				} else {
					params = []byte(`{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}`)
				}
			}
			if strings.TrimSpace(desc) == "" {
				if typ == "shell" {
					desc = "Run shell commands on the API client. Pass each command string in commands."
				} else {
					desc = "Run a command on the API client. Pass an argv array or the exact command string in command."
				}
			}
			exposed, namespace, bare := name, "", ""
			if parent != "" {
				namespace = parent
				bare = name
				exposed = flattenToolName(parent, name)
			}
			if err := addClientTool(tools, seen, ClientTool{
				Name: exposed, Description: desc, Parameters: append(json.RawMessage(nil), params...), Namespace: namespace, BareName: bare, Kind: typ,
			}); err != nil {
				return fmt.Errorf("tools[%d]: %w", i, err)
			}
			continue
		case "apply_patch":
			if name == "" {
				name = "apply_patch"
			}
			if strings.TrimSpace(desc) == "" {
				desc = "Create, update, or delete one file on the API client."
			}
			if len(params) == 0 || bytes.Equal(params, []byte("null")) || !json.Valid(params) || params[0] != '{' {
				params = []byte(`{"type":"object","properties":{"operation_type":{"type":"string","enum":["create_file","update_file","delete_file"]},"path":{"type":"string"},"diff":{"type":"string","description":"V4A diff; prefix new lines with + for create_file, use @@ hunks for update_file."}},"required":["operation_type","path"]}`)
			}
			exposed, namespace, bare := name, "", ""
			if parent != "" {
				namespace = parent
				bare = name
				exposed = flattenToolName(parent, name)
			}
			if err := addClientTool(tools, seen, ClientTool{
				Name: exposed, Description: desc, Parameters: append(json.RawMessage(nil), params...), Namespace: namespace, BareName: bare, Kind: "apply_patch",
			}); err != nil {
				return fmt.Errorf("tools[%d]: %w", i, err)
			}
			continue
		}
		if name == "" || strings.ContainsAny(name, " \t\r\n") {
			// Built-in tool types we do not execute (audio, file search variants, and
			// future OpenAI tools) are ignored. A function tool still needs a name.
			if typ != "" && typ != "function" {
				continue
			}
			return fmt.Errorf("tools[%d]: only named function tools are supported", i)
		}
		if len(params) == 0 || bytes.Equal(params, []byte("null")) || !json.Valid(params) || params[0] != '{' {
			params = []byte(`{"type":"object","properties":{}}`)
		}
		exposed, namespace, bare := name, "", ""
		if parent != "" {
			namespace = parent
			bare = name
			exposed = flattenToolName(parent, name)
		}
		if err := addClientTool(tools, seen, ClientTool{
			Name: exposed, Description: desc, Parameters: append(json.RawMessage(nil), params...), Namespace: namespace, BareName: bare,
		}); err != nil {
			return fmt.Errorf("tools[%d]: %w", i, err)
		}
	}
	return nil
}

func customClientTool(name, description string, params json.RawMessage, parent string) ClientTool {
	params = bytes.TrimSpace(params)
	if len(params) == 0 || bytes.Equal(params, []byte("null")) || !json.Valid(params) || params[0] != '{' {
		params = []byte(`{"type":"object","properties":{"input":{"type":"string"}},"required":["input"]}`)
	}
	exposed, namespace, bare := name, "", ""
	if parent != "" {
		namespace = parent
		bare = name
		exposed = flattenToolName(parent, name)
	}
	return ClientTool{
		Name: exposed, Description: description, Parameters: append(json.RawMessage(nil), params...), Custom: true, Namespace: namespace, BareName: bare,
	}
}

func addClientTool(tools *[]ClientTool, seen map[string]bool, tool ClientTool) error {
	if tool.Name == "" || strings.ContainsAny(tool.Name, " \t\r\n") {
		return errors.New("only named function tools are supported")
	}
	if seen[tool.Name] {
		return errors.New("duplicate function name")
	}
	seen[tool.Name] = true
	*tools = append(*tools, tool)
	return nil
}

func hostedClientTool(typ string) bool {
	switch typ {
	case "web_search", "web_search_preview", "file_search", "code_interpreter", "image_generation", "tool_search", "mcp", "computer", "computer_use", "computer_use_preview", "x_search":
		return true
	default:
		return false
	}
}

func flattenToolName(namespace, name string) string {
	const maxLen = 64
	full := namespace + "__" + name
	if len(full) <= maxLen {
		return full
	}
	sum := sha256.Sum256([]byte(full))
	suffix := "__" + hex.EncodeToString(sum[:4])
	prefixLen := maxLen - len(suffix)
	var prefix strings.Builder
	for _, ch := range full {
		if prefix.Len()+len(string(ch)) > prefixLen {
			break
		}
		prefix.WriteRune(ch)
	}
	return prefix.String() + suffix
}

func rawJSONText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	if raw[0] == '"' {
		var text string
		if json.Unmarshal(raw, &text) == nil {
			return text
		}
	}
	return string(raw)
}

func firstID(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func appendContent(out *strings.Builder, p *Prompt, m message) error {
	raw := bytes.TrimSpace(m.Content)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return errEmptyContent
	}
	switch raw[0] {
	case '"':
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			return err
		}
		if strings.TrimSpace(text) == "" {
			return errEmptyContent
		}
		out.WriteString(text)
		return nil
	case '{':
		wrapped := make([]byte, 0, len(raw)+2)
		wrapped = append(wrapped, '[')
		wrapped = append(wrapped, raw...)
		wrapped = append(wrapped, ']')
		raw = wrapped
	case '[':
	default:
		out.Write(raw)
		return nil
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return errors.New("expected text or a nonempty content-part array")
	}
	if len(parts) == 0 {
		return errEmptyContent
	}
	wrote := false
	meaningful := false
	ignoredNotes := false
	for _, part := range parts {
		if m.Role == "assistant" {
			var header struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(part, &header)
			switch header.Type {
			case "thinking", "reasoning", "reasoning_text", "redacted_thinking":
				ignoredNotes = true
				continue
			}
		}
		piece, imageURL, skip, err := interpretContentPart(part)
		if err != nil {
			return err
		}
		if skip {
			continue
		}
		if imageURL != "" {
			if m.Role != "user" || len(p.Images) >= 5 {
				piece = "[image]"
			} else {
				img, err := imageFromURL(imageURL)
				if err != nil {
					return err
				}
				p.Images = append(p.Images, img)
				piece = fmt.Sprintf("[image %d]", len(p.Images))
			}
		}
		if piece == "" {
			continue
		}
		if wrote {
			out.WriteByte('\n')
		}
		wrote = true
		out.WriteString(piece)
		if strings.TrimSpace(piece) != "" {
			meaningful = true
		}
	}
	if !meaningful {
		if ignoredNotes {
			return errEmptyContent
		}
		if recovered := strings.TrimSpace(optionalText(bytes.TrimSpace(m.Content))); recovered != "" {
			out.Reset()
			out.WriteString(recovered)
			return nil
		}
		return errEmptyContent
	}
	return nil
}

func messageMayOmitText(m message) bool {
	if len(m.ToolCalls) > 0 {
		return true
	}
	return m.Role == "tool" || m.Role == "function"
}

func messageLabel(i int, m message) string {
	role := strings.TrimSpace(m.Role)
	if role == "" {
		role = strings.TrimSpace(m.Type)
	}
	if role == "" {
		role = "unknown"
	}
	label := fmt.Sprintf("message %d (role=%s", i, role)
	if id := firstID(m.ToolCallID, m.CallID); id != "" {
		label += ", tool_call_id=" + id
	}
	if n := len(m.ToolCalls); n > 0 {
		label += fmt.Sprintf(", tool_calls=%d", n)
	}
	if kind := contentKind(m.Content); kind != "" {
		label += ", content=" + kind
	}
	return label + ")"
}

func contentKind(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	switch {
	case len(raw) == 0:
		return "missing"
	case bytes.Equal(raw, []byte("null")):
		return "null"
	case raw[0] == '"':
		return "string"
	case raw[0] == '[':
		return "array"
	case raw[0] == '{':
		return "object"
	default:
		return "other"
	}
}

func looseItemText(p *Prompt, m message) (string, error) {
	var body strings.Builder
	raw := bytes.TrimSpace(m.Content)
	if len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		if err := appendContent(&body, p, m); err != nil && !errors.Is(err, errEmptyContent) {
			return "", err
		}
	}
	if strings.TrimSpace(body.String()) != "" {
		return body.String(), nil
	}
	return optionalMessageText(m.Summary, m.Output, m.Input, m.ReasoningContent, m.Reasoning, m.Refusal), nil
}

func optionalMessageText(raws ...json.RawMessage) string {
	var body strings.Builder
	for _, raw := range raws {
		s := optionalText(raw)
		if strings.TrimSpace(s) == "" {
			continue
		}
		if body.Len() > 0 {
			body.WriteByte('\n')
		}
		body.WriteString(s)
	}
	return body.String()
}

func optionalText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) || bytes.Equal(raw, []byte("[]")) || bytes.Equal(raw, []byte("{}")) {
		return ""
	}
	if raw[0] == '"' {
		var text string
		if json.Unmarshal(raw, &text) == nil {
			return text
		}
	}
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return ""
	}
	var body strings.Builder
	collectJSONText(value, &body)
	return body.String()
}

func collectJSONText(value any, body *strings.Builder) {
	switch item := value.(type) {
	case string:
		if strings.TrimSpace(item) == "" {
			return
		}
		if body.Len() > 0 {
			body.WriteByte('\n')
		}
		body.WriteString(item)
	case []any:
		for _, child := range item {
			collectJSONText(child, body)
		}
	case map[string]any:
		seen := map[string]bool{}
		for _, key := range []string{"text", "thinking", "reasoning", "refusal", "content", "summary", "output", "input", "stdout", "stderr", "result", "message"} {
			seen[key] = true
			if child, ok := item[key]; ok {
				collectJSONText(child, body)
			}
		}
		rest := make([]string, 0, len(item))
		for key := range item {
			if seen[key] || skipJSONKey(key) {
				continue
			}
			rest = append(rest, key)
		}
		sort.Strings(rest)
		for _, key := range rest {
			collectJSONText(item[key], body)
		}
	}
}

func skipJSONKey(key string) bool {
	switch key {
	case "type", "id", "cache_control", "annotations", "status", "detail", "logprobs", "encrypted_content", "signature", "index", "format", "call_id", "tool_call_id":
		return true
	default:
		return false
	}
}

func customCallText(m message) string {
	if len(m.Input) == 0 {
		return rawJSONText(m.Arguments)
	}
	return rawJSONText(m.Input)
}

// A Responses proxy may put a function object in input, or concatenate
// the full argument delta with the done snapshot. Collapse only identical
// complete objects, never a partial prefix, conflicting copies or free text.
// Render the same value into the history that we later verify.
func responseFunctionArguments(m message) string {
	if !strings.HasPrefix(firstID(m.CallID, m.ToolCallID, m.ID), "call_ci_") {
		return rawJSONText(m.Arguments)
	}
	raw := m.Arguments
	if len(raw) == 0 {
		raw = m.Input
	}
	args := callArguments(raw)
	s := strings.TrimSpace(args)
	if !strings.HasPrefix(s, "{") || !strings.HasSuffix(s, "}") || json.Valid([]byte(s)) {
		return args
	}
	d := json.NewDecoder(strings.NewReader(s))
	var first json.RawMessage
	if d.Decode(&first) != nil {
		return args
	}
	object := string(first)
	rest := strings.TrimSpace(s[d.InputOffset():])
	for copies := 1; copies < 4 && strings.HasPrefix(rest, object); copies++ {
		rest = strings.TrimSpace(rest[len(object):])
		if rest == "" {
			return object
		}
	}
	return args
}

func callArguments(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "{}"
	}
	if raw[0] == '"' {
		var text string
		if json.Unmarshal(raw, &text) == nil {
			if strings.TrimSpace(text) == "" {
				return "{}"
			}
			return text
		}
	}
	return string(raw)
}

func interpretContentPart(raw json.RawMessage) (text, imageURL string, skip bool, err error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", "", true, nil
	}
	if raw[0] == '"' {
		var piece string
		if json.Unmarshal(raw, &piece) != nil || strings.TrimSpace(piece) == "" {
			return "", "", true, nil
		}
		return piece, "", false, nil
	}
	if raw[0] != '{' {
		return string(raw), "", false, nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return "", "", true, nil
	}
	switch jsonString(fields["type"]) {
	case "", "text", "input_text", "output_text":
		piece := jsonString(fields["text"])
		if strings.TrimSpace(piece) == "" {
			return "", "", true, nil
		}
		return piece, "", false, nil
	case "refusal":
		piece := jsonString(fields["refusal"])
		if piece == "" {
			piece = jsonString(fields["text"])
		}
		if strings.TrimSpace(piece) == "" {
			return "", "", true, nil
		}
		return piece, "", false, nil
	case "thinking", "reasoning", "reasoning_text", "redacted_thinking":
		piece := firstJSONString(fields, "thinking", "text", "reasoning", "summary")
		if strings.TrimSpace(piece) == "" {
			return "", "", true, nil
		}
		return piece, "", false, nil
	case "image_url", "input_image", "image":
		ref, err := partImageRef(fields)
		if err != nil {
			return "", "", false, err
		}
		return "", ref, false, nil
	case "input_file", "file":
		return "[file]", "", false, nil
	case "input_audio", "audio":
		return "[audio]", "", false, nil
	default:
		piece := firstJSONString(fields, "text", "thinking", "refusal")
		if strings.TrimSpace(piece) == "" {
			return "", "", true, nil
		}
		return piece, "", false, nil
	}
}

func partImageRef(fields map[string]json.RawMessage) (string, error) {
	for _, key := range []string{"image_url", "url"} {
		ref, ok, err := imageRefFromRaw(fields[key])
		if err != nil {
			return "", err
		}
		if ok {
			return ref, nil
		}
	}
	if raw := bytes.TrimSpace(fields["source"]); len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		return imageRefFromSource(raw)
	}
	return "", errors.New("invalid image_url")
}

func imageRefFromRaw(raw json.RawMessage) (string, bool, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", false, nil
	}
	if raw[0] == '"' {
		var ref string
		if json.Unmarshal(raw, &ref) != nil || ref == "" {
			return "", true, errors.New("invalid image_url")
		}
		return ref, true, nil
	}
	var img struct {
		URL string `json:"url"`
	}
	if json.Unmarshal(raw, &img) != nil || img.URL == "" {
		return "", true, errors.New("invalid image_url")
	}
	return img.URL, true, nil
}

func imageRefFromSource(raw json.RawMessage) (string, error) {
	var source struct {
		Type      string `json:"type"`
		URL       string `json:"url"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
	}
	if json.Unmarshal(raw, &source) != nil {
		return "", errors.New("invalid image_url")
	}
	if source.URL != "" {
		return source.URL, nil
	}
	if source.Data != "" {
		mime := source.MediaType
		if mime == "" {
			mime = "image/png"
		}
		return "data:" + mime + ";base64," + source.Data, nil
	}
	return "", errors.New("invalid image_url")
}

func jsonString(raw json.RawMessage) string {
	return optionalText(raw)
}

func firstJSONString(fields map[string]json.RawMessage, keys ...string) string {
	for _, key := range keys {
		if text := jsonString(fields[key]); strings.TrimSpace(text) != "" {
			return text
		}
	}
	return ""
}

func imageFromURL(raw string) (Image, error) {
	const maxBytes = 15 << 20
	if !strings.HasPrefix(raw, "data:") {
		// Validate the URL shape only. Cursor fetches it, not the gateway.
		u, err := url.Parse(raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
			return Image{}, errors.New("image_url must be an HTTP(S) URL or supported data URL")
		}
		return Image{URL: raw}, nil
	}
	mime, data, ok := strings.Cut(raw[len("data:"):], ";base64,")
	if !ok || len(data) == 0 || len(data) > base64.StdEncoding.EncodedLen(maxBytes) {
		return Image{}, errors.New("invalid or oversized base64 image (maximum 15 MiB)")
	}
	switch mime {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
	default:
		return Image{}, errors.New("unsupported image MIME type")
	}
	n, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding, strings.NewReader(data)))
	if err != nil || n == 0 || n > maxBytes {
		return Image{}, errors.New("invalid base64 image")
	}
	return Image{Data: data, MIMEType: mime}, nil
}
