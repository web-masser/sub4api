package cursorcloud

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"strings"
)

// normalizeInferenceJSON drops nulls and coerces the optional scalars that
// OpenAI clients send with the wrong JSON type. A null tool_calls array or
// store: null must not reject the whole conversation.
func normalizeInferenceJSON(b []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(b)))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("expected one JSON value")
	}
	root, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("expected a JSON object")
	}
	stripNulls(root)
	coerceOptionalRoot(root)
	if msgs, ok := root["messages"]; ok {
		root["messages"] = coerceMessageList(msgs)
	}
	if in, ok := root["input"]; ok {
		if _, isStr := in.(string); !isStr {
			root["input"] = coerceMessageList(in)
		}
	}
	if tools, ok := root["tools"]; ok {
		switch item := tools.(type) {
		case []any:
		case map[string]any:
			root["tools"] = []any{item}
		default:
			delete(root, "tools")
		}
	}
	return json.Marshal(root)
}

func stripNulls(v any) {
	switch item := v.(type) {
	case map[string]any:
		for key, child := range item {
			if child == nil {
				delete(item, key)
				continue
			}
			// An object-form function argument is payload, not an optional
			// envelope. Removing null members changes the echoed operation.
			if key == "arguments" || (key == "input" && item["type"] == "function_call") {
				continue
			}
			stripNulls(child)
		}
	case []any:
		for _, child := range item {
			stripNulls(child)
		}
	}
}

func coerceOptionalRoot(root map[string]any) {
	coerceBool(root, "stream")
	coerceBool(root, "parallel_tool_calls")
	coerceBool(root, "store")
	coerceN(root)
	coerceStringField(root, "user")
	coerceStringField(root, "instructions")
	coerceStringField(root, "model")
	if raw, ok := root["stream_options"]; ok {
		obj, isObj := raw.(map[string]any)
		if !isObj {
			delete(root, "stream_options")
		} else {
			coerceBool(obj, "include_usage")
		}
	}
	if raw, ok := root["metadata"]; ok {
		if _, isObj := raw.(map[string]any); !isObj {
			delete(root, "metadata")
		}
	}
}

func coerceMessageList(v any) any {
	switch item := v.(type) {
	case []any:
		for _, child := range item {
			if msg, ok := child.(map[string]any); ok {
				coerceMessage(msg)
			}
		}
		return item
	case map[string]any:
		coerceMessage(item)
		return []any{item}
	default:
		return []any{}
	}
}

func coerceMessage(m map[string]any) {
	for _, key := range []string{"type", "id", "status", "role", "name", "tool_call_id", "call_id", "namespace"} {
		coerceStringField(m, key)
	}
	calls, ok := m["tool_calls"].([]any)
	if !ok {
		if _, present := m["tool_calls"]; present {
			delete(m, "tool_calls")
		}
		return
	}
	for _, call := range calls {
		obj, ok := call.(map[string]any)
		if !ok {
			continue
		}
		for _, key := range []string{"id", "call_id", "type", "name"} {
			coerceStringField(obj, key)
		}
		coerceArguments(obj)
		if fn, ok := obj["function"].(map[string]any); ok {
			coerceStringField(fn, "name")
			coerceArguments(fn)
		}
	}
}

func coerceArguments(m map[string]any) {
	v, ok := m["arguments"]
	if !ok || v == nil {
		return
	}
	switch v.(type) {
	case string, map[string]any, []any:
	default:
		m["arguments"] = "{}"
	}
}

func coerceStringField(m map[string]any, key string) {
	v, ok := m[key]
	if !ok || v == nil {
		return
	}
	switch t := v.(type) {
	case string:
	case json.Number:
		m[key] = t.String()
	case bool:
		if t {
			m[key] = "true"
		} else {
			m[key] = "false"
		}
	default:
		delete(m, key)
	}
}

func coerceBool(m map[string]any, key string) {
	v, ok := m[key]
	if !ok || v == nil {
		return
	}
	switch t := v.(type) {
	case bool:
	case json.Number:
		m[key] = t.String() != "0"
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "true", "1", "yes":
			m[key] = true
		case "false", "0", "no", "":
			m[key] = false
		default:
			delete(m, key)
		}
	default:
		delete(m, key)
	}
}

func coerceN(m map[string]any) {
	v, ok := m["n"]
	if !ok || v == nil {
		return
	}
	var text string
	switch t := v.(type) {
	case json.Number:
		text = t.String()
	case string:
		text = strings.TrimSpace(t)
	default:
		delete(m, "n")
		return
	}
	i, err := strconv.Atoi(text)
	if err != nil {
		f, ferr := strconv.ParseFloat(text, 64)
		if ferr != nil || f != float64(int(f)) {
			delete(m, "n")
			return
		}
		i = int(f)
	}
	m["n"] = i
}
