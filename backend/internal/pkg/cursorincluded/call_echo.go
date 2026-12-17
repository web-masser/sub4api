package cursorincluded

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"strings"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/shopspring/decimal"
)

// Canonicalize JSON numbers, not numeric strings. Never round through a
// float64 (large IDs) or expand a caller-supplied unbounded exponent.
func normalizeCallNumbers(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, child := range x {
			x[k] = normalizeCallNumbers(child)
		}
	case []any:
		for i, child := range x {
			x[i] = normalizeCallNumbers(child)
		}
	case json.Number:
		if len(x) <= 128 && strings.ContainsAny(x.String(), ".eE") {
			n, err := decimal.NewFromString(x.String())
			if err == nil && n.Exponent() >= -128 && n.Exponent() <= 128 {
				return json.Number(n.String())
			}
		}
	}
	return v
}

// Only remove top-level optionals described by the original tool schema.
// In particular, null in an undeclared payload, nullable data or a required
// field can be meaningful. Never drop an unknown key or coerce a string.
func normalizeOptionalFields(fields map[string]any, name string, req *cursorcloud.CreateAgentRequest) {
	for _, tool := range req.Tools {
		if tool.Name != name || tool.Custom || tool.Kind != "" || len(tool.Parameters) == 0 {
			continue
		}
		var schema struct {
			Required   []string                   `json:"required"`
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if json.Unmarshal(tool.Parameters, &schema) != nil {
			return
		}
		for _, k := range schema.Required {
			delete(schema.Properties, k)
		}
		for k, value := range fields {
			raw, ok := schema.Properties[k]
			if !ok {
				continue
			}
			var p struct {
				Type     string          `json:"type"`
				Nullable bool            `json:"nullable"`
				Default  json.RawMessage `json:"default"`
			}
			if json.Unmarshal(raw, &p) != nil || p.Nullable {
				continue
			}
			switch p.Type {
			case "string", "number", "integer", "boolean", "array", "object":
			default:
				continue
			}
			if value == nil {
				delete(fields, k)
			} else if len(p.Default) != 0 {
				var def any
				d := json.NewDecoder(bytes.NewReader(p.Default))
				d.UseNumber()
				if d.Decode(&def) == nil {
					want, _ := json.Marshal(normalizeCallNumbers(def))
					got, _ := json.Marshal(value)
					if bytes.Equal(want, got) {
						delete(fields, k)
					}
				}
			}
		}
		return
	}
}

func (r *roundRecord) matchesEcho(c cursorcloud.ToolCall, req *cursorcloud.CreateAgentRequest) bool {
	calls := []cursorcloud.ToolCall{c}
	if callDigest(calls) == r.Calls {
		return true
	}
	if !req.Responses || r.Echo == [32]byte{} {
		return false
	}
	// Never let the caller change a default to explain a changed argument.
	profile, err := toolProfile(*req)
	return err == nil && profile == r.Profile && digestCalls(calls, req) == r.Echo
}

// The same Responses call can appear in both output_item.done and
// response.completed. Check every copy, not merely the last one. Never
// accept a different operation by matching just its call_id or tool name.
func (r *roundRecord) callEchoMismatch(req cursorcloud.CreateAgentRequest) string {
	calls := req.ToolOutputCalls
	if len(calls) == 0 {
		return "" // only a still-live callback may omit the echo
	}
	// Keep the old multi-call checkpoint contract exact. New Included
	// responses issue one call; a repeated echo must match that one call.
	if len(req.ToolOutputs) != 1 {
		if len(calls) != len(req.ToolOutputs) {
			return "count"
		}
		if callDigest(calls) != r.Calls {
			return "content"
		}
		return ""
	}
	for _, c := range calls {
		if _, ok := req.ToolOutputs[c.ID]; !ok {
			return "id"
		}
		if r.matchesEcho(c, &req) {
			continue
		}
		if alias := declaredEchoName(c.Name, req); alias != "" {
			c.Name = alias
			if r.matchesEcho(c, &req) {
				continue
			}
		}
		// A proxy may JSON-encode a function arguments string twice.
		// Never reinterpret freeform custom tool input as JSON.
		args := strings.TrimSpace(c.Arguments)
		if !req.CustomNames[c.Name] && strings.HasPrefix(args, `"`) && json.Unmarshal([]byte(args), &c.Arguments) == nil &&
			strings.HasPrefix(strings.TrimSpace(c.Arguments), "{") && json.Valid([]byte(c.Arguments)) &&
			r.matchesEcho(c, &req) {
			continue
		}
		if r.CallName == [32]byte{} {
			return "content"
		}
		if sha256.Sum256([]byte(c.Name)) != r.CallName {
			return "name"
		}
		return "arguments"
	}
	return ""
}

// Restore a unique declared function, never an ambiguous suffix. A matching
// alias alone is not sufficient: ID, name and arguments are rehashed above.
func declaredEchoName(name string, req cursorcloud.CreateAgentRequest) string {
	if req.FunctionNames[name] || req.CustomNames[name] {
		return ""
	}
	var match string
	for _, prefix := range []string{"functions.", "functions__"} {
		if bare, ok := strings.CutPrefix(name, prefix); ok && req.FunctionNames[bare] {
			match = bare
		}
	}
	for full, ns := range req.NamespaceTools {
		if ns.Name != name && ns.Namespace+"."+ns.Name != name {
			continue
		}
		if !req.FunctionNames[full] || (match != "" && match != full) {
			return ""
		}
		match = full
	}
	return match
}
