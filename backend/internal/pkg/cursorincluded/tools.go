package cursorincluded

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/tidwall/gjson"
)

// WorkspaceForKey is the per-account directory used by local file and shell tools.
func WorkspaceForKey(apiKey string) (string, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return "", errors.New("missing Cursor API key")
	}
	sum := sha256.Sum256([]byte(apiKey))
	dir := filepath.Join(os.TempDir(), "cursor-included-files", hex.EncodeToString(sum[:8]))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

func customToolDefs(tools []cursorcloud.ClientTool) map[string]any {
	out := make(map[string]any, len(tools))
	for _, tool := range tools {
		var schema any
		if json.Unmarshal(tool.Parameters, &schema) != nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		def := map[string]any{"inputSchema": schema}
		if strings.TrimSpace(tool.Description) != "" {
			def["description"] = tool.Description
		}
		out[tool.Name] = def
	}
	return out
}

// overlappingBuiltins names the SDK tools that would do the client's job
// on the gateway disk. Public names come from the SDK ToolCall vocabulary.
// edit covers both Write and StrReplace. There is no separate public "write"
// tool; sending that name makes CreateAgent fail. task children keep their
// own edit and shell unless task itself is removed.
// Client names follow the agent tool ids.
func overlappingBuiltins(tools []cursorcloud.ClientTool) []string {
	file, read, grepTool, globTool, lsTool, search := false, false, false, false, false, false
	shell, webSearch, webFetch := false, false, false
	todos, readTodo, lints, plan, question, taskTool, computer, screen := false, false, false, false, false, false, false, false
	image := false
	mode, fetchTool, mcpList, mcpRead, mcpTools := false, false, false, false, false
	for _, tool := range tools {
		switch tool.Kind {
		case "apply_patch":
			file = true
		case "shell", "local_shell":
			shell = true
		}
		switch canonicalToolName(tool.Name) {
		case "applypatch", "applydiff", "write", "writefile", "writetofile", "filewrite",
			"edit", "editfile", "strreplace", "searchreplace",
			"replaceinfile", "reapply", "delete", "deletefile", "createfile", "savefile", "multiedit",
			"strreplaceeditor", "strreplacebasededittool", "notebookedit", "editnotebook", "applyagentdiff",
			"updatefile", "patchfile", "writecanvas":
			file = true
		case "read", "readfile":
			read = true
		case "grep", "grepsearch", "ripgrep", "searchfiles", "ripgreprawsearch":
			grepTool = true
		case "glob", "globfilesearch", "findfiles":
			globTool = true
		case "ls", "listdir", "listfiles", "listfolder", "listdirectory":
			lsTool = true
		case "semsearch", "semanticsearch", "codebasesearch":
			search = true
		case "shell", "localshell", "bash", "exec", "execute", "executecommand", "runterminalcmd",
			"runterminalcommand", "runcommand", "powershell", "shellcommand", "killshell",
			"bashcommand", "awaitshell", "awaitcommand", "writeshellstdin":
			shell = true
		case "websearch":
			webSearch = true
		case "webfetch":
			webFetch = true
		case "fetch", "urlfetch":
			fetchTool = true
		case "todowrite", "updatetodos", "updatetodo":
			todos = true
		case "todoread", "readtodos", "readtodo":
			readTodo = true
		case "readlints":
			lints = true
		case "createplan":
			plan = true
		case "askquestion", "askuserquestion":
			question = true
		case "task", "subagent", "agent":
			taskTool = true
		case "computeruse":
			computer = true
		case "recordscreen":
			screen = true
		case "generateimage":
			image = true
		case "switchmode":
			mode = true
		case "listmcpresources":
			mcpList = true
		case "readmcpresource", "fetchmcpresource":
			mcpRead = true
		case "getmcptools":
			mcpTools = true
		}
	}
	var out []string
	if file {
		out = append(out, "edit", "delete", "applyAgentDiff", "generateImage", "task", "writeCanvas")
	}
	if read {
		out = append(out, "read")
	}
	if grepTool {
		out = append(out, "grep")
	}
	if globTool {
		out = append(out, "glob")
	}
	if lsTool {
		out = append(out, "ls")
	}
	if search {
		out = append(out, "semSearch")
	}
	if shell {
		out = appendUnique(out, "shell", "execute", "await", "task")
	}
	if webSearch {
		out = append(out, "webSearch")
	}
	if webFetch {
		out = append(out, "webFetch")
	}
	if fetchTool {
		out = append(out, "fetch")
	}
	if todos {
		out = append(out, "updateTodos")
	}
	if readTodo {
		out = append(out, "readTodos")
	}
	if lints {
		out = append(out, "readLints")
	}
	if plan {
		out = append(out, "createPlan")
	}
	if question {
		out = append(out, "askQuestion")
	}
	if taskTool {
		out = appendUnique(out, "task")
	}
	if computer {
		out = append(out, "computerUse")
	}
	if screen {
		out = append(out, "recordScreen")
	}
	if image {
		out = appendUnique(out, "generateImage")
	}
	if mode {
		out = append(out, "switchMode")
	}
	if mcpList {
		out = append(out, "listMcpResources")
	}
	if mcpRead {
		out = append(out, "readMcpResource")
	}
	if mcpTools {
		out = append(out, "getMcpTools")
	}
	return out
}

func appendUnique(out []string, names ...string) []string {
	seen := make(map[string]bool, len(out)+len(names))
	for _, name := range out {
		seen[name] = true
	}
	for _, name := range names {
		if seen[name] {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

func bareToolName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if i := strings.LastIndex(name, "__"); i >= 0 {
		name = name[i+2:]
	}
	if i := strings.LastIndex(name, "."); i >= 0 {
		name = name[i+1:]
	}
	return strings.ReplaceAll(name, "-", "_")
}

// canonicalToolName folds case, hyphens, and underscores so WriteFile and
// write_file select the same built-in. The SDK matches disallowedTools by
// its public name, and a missed alias leaves that built-in running in the
// gateway workspace.
func canonicalToolName(name string) string {
	return strings.ReplaceAll(bareToolName(name), "_", "")
}

func containsTool(names []string, want string) bool {
	for _, name := range names {
		if name == want {
			return true
		}
	}
	return false
}

type toolSession struct {
	mu    sync.Mutex
	calls []cursorcloud.ToolCall
}

var toolSessions sync.Map

func beginToolSession(agentID string) {
	toolSessions.Store(agentID, &toolSession{})
}

func endToolSession(agentID string) {
	toolSessions.Delete(agentID)
}

func toolCallsFor(agentID string) []cursorcloud.ToolCall {
	v, ok := toolSessions.Load(agentID)
	if !ok {
		return nil
	}
	session := v.(*toolSession)
	session.mu.Lock()
	defer session.mu.Unlock()
	if len(session.calls) == 0 {
		return nil
	}
	return append([]cursorcloud.ToolCall(nil), session.calls...)
}

// recordStreamToolCalls keeps client-owned calls that show up on the run
// stream. The host callback is the primary path; this covers a call whose
// callback was not delivered. Built-in write, edit, and shell stay local.
func recordStreamToolCalls(agentID string, frames [][]byte, tools []cursorcloud.ClientTool) {
	session := sessionFor(agentID)
	if session == nil {
		return
	}
	allowed := make(map[string]bool, len(tools))
	for _, tool := range tools {
		if name := strings.TrimSpace(tool.Name); name != "" {
			allowed[name] = true
		}
	}
	for _, frame := range frames {
		for _, call := range streamToolCalls(frame) {
			if !allowed[call.Name] {
				continue
			}
			if call.ID == "" {
				var buf [8]byte
				_, _ = rand.Read(buf[:])
				call.ID = "call_" + hex.EncodeToString(buf[:])
			}
			session.add(call)
		}
	}
}

func streamToolCalls(frame []byte) []cursorcloud.ToolCall {
	var out []cursorcloud.ToolCall
	typ := gjson.GetBytes(frame, "sdkMessage.type").String()
	msg := gjson.GetBytes(frame, "sdkMessage.message")
	if typ == "tool_call" && msg.Exists() {
		if call, ok := toolCallFromNode(msg); ok {
			out = append(out, call)
		}
	}
	content := msg.Get("message.content")
	if !content.Exists() {
		content = msg.Get("content")
	}
	if !content.IsArray() {
		return out
	}
	for _, part := range content.Array() {
		if part.Get("type").String() != "tool_use" {
			continue
		}
		name := strings.TrimSpace(part.Get("name").String())
		if name == "" {
			continue
		}
		args := part.Get("input").Raw
		if strings.TrimSpace(args) == "" || args == "null" {
			args = "{}"
		}
		id := firstNonEmpty(part.Get("id").String(), part.Get("call_id").String())
		out = append(out, cursorcloud.ToolCall{ID: id, Name: name, Arguments: args})
	}
	return out
}

func toolCallFromNode(msg gjson.Result) (cursorcloud.ToolCall, bool) {
	name := strings.TrimSpace(firstNonEmpty(msg.Get("name").String(), msg.Get("toolName").String()))
	if name == "" {
		return cursorcloud.ToolCall{}, false
	}
	if msg.Get("status").String() == "error" {
		return cursorcloud.ToolCall{}, false
	}
	args := msg.Get("args").Raw
	if strings.TrimSpace(args) == "" || args == "null" {
		args = msg.Get("input").Raw
	}
	if strings.TrimSpace(args) == "" || args == "null" {
		args = "{}"
	}
	id := firstNonEmpty(msg.Get("call_id").String(), msg.Get("callId").String(), msg.Get("toolCallId").String())
	return cursorcloud.ToolCall{ID: id, Name: name, Arguments: args}, true
}

func (s *toolSession) add(call cursorcloud.ToolCall) {
	call.Arguments = normalizeShellArguments(call.Name, call.Arguments)
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, existing := range s.calls {
		if call.ID != "" && existing.ID == call.ID {
			if richerArguments(call.Arguments, existing.Arguments) {
				s.calls[i].Arguments = call.Arguments
			}
			if call.Name != "" {
				s.calls[i].Name = call.Name
			}
			return
		}
		if sameToolCall(existing, call) {
			return
		}
	}
	if len(s.calls) >= 8 {
		return
	}
	s.calls = append(s.calls, call)
}

func sameToolCall(a, b cursorcloud.ToolCall) bool {
	if a.ID != "" && a.ID == b.ID {
		return true
	}
	return a.Name == b.Name && canonicalArguments(a.Arguments) == canonicalArguments(b.Arguments)
}

func richerArguments(next, prev string) bool {
	next = strings.TrimSpace(next)
	prev = strings.TrimSpace(prev)
	if next == "" || next == "{}" || next == "null" {
		return false
	}
	if prev == "" || prev == "{}" || prev == "null" {
		return true
	}
	return len(next) > len(prev)
}

func canonicalArguments(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || !json.Valid([]byte(raw)) {
		return raw
	}
	var value any
	if json.Unmarshal([]byte(raw), &value) != nil {
		return raw
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return raw
	}
	return string(encoded)
}

func (s *toolSession) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.calls)
}

func normalizeShellArguments(name, args string) string {
	base := name
	if i := strings.LastIndex(base, "__"); i >= 0 {
		base = base[i+2:]
	}
	if base != "local_shell" && base != "shell" {
		return args
	}
	command := ""
	if gjson.Get(args, "command").IsArray() {
		var parts []string
		for _, part := range gjson.Get(args, "command").Array() {
			if text := strings.TrimSpace(part.String()); text != "" {
				parts = append(parts, text)
			}
		}
		if base == "local_shell" && len(parts) > 0 {
			encoded, err := json.Marshal(map[string]any{"command": parts})
			if err != nil {
				return args
			}
			return string(encoded)
		}
		command = strings.Join(parts, " ")
	} else {
		command = strings.TrimSpace(gjson.Get(args, "command").String())
	}
	if command == "" {
		command = strings.TrimSpace(gjson.Get(args, "input").String())
	}
	if command == "" {
		return args
	}
	encoded, err := json.Marshal(map[string]string{"command": command})
	if err != nil {
		return args
	}
	return string(encoded)
}

// sessionFor finds the agent that owns a host tool callback. A missing agent id
// still belongs to the only live session; concurrent sessions are never guessed.
func sessionFor(agentID string) *toolSession {
	if value, ok := toolSessions.Load(agentID); ok {
		return value.(*toolSession)
	}
	var only *toolSession
	n := 0
	toolSessions.Range(func(_, value any) bool {
		n++
		only = value.(*toolSession)
		return true
	})
	if n == 1 {
		return only
	}
	return nil
}

var (
	toolCallbackMu    sync.Mutex
	toolCallbackURL   string
	toolCallbackToken string
)

func bindToolCallback(ctx context.Context, ep bridgeEndpoint) error {
	toolCallbackMu.Lock()
	defer toolCallbackMu.Unlock()
	if toolCallbackURL == "" {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		var buf [24]byte
		if _, err := rand.Read(buf[:]); err != nil {
			_ = ln.Close()
			return err
		}
		toolCallbackToken = hex.EncodeToString(buf[:])
		toolCallbackURL = "http://" + ln.Addr().String()
		server := &http.Server{Handler: http.HandlerFunc(handleToolCallback)}
		go func() { _ = server.Serve(ln) }()
	}
	body, err := json.Marshal(map[string]string{
		"url":       toolCallbackURL,
		"authToken": toolCallbackToken,
	})
	if err != nil {
		return err
	}
	if _, err = ep.postJSON(ctx, "/sdk.v1.SdkBridgeControlService/SetToolCallback", body); err != nil {
		return err
	}
	return nil
}

func handleToolCallback(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !strings.Contains(r.URL.Path, "CallCustomTool") {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+toolCallbackToken {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	name := firstNonEmpty(gjson.GetBytes(raw, "toolName").String(), gjson.GetBytes(raw, "tool_name").String())
	agentID := firstNonEmpty(gjson.GetBytes(raw, "agentId").String(), gjson.GetBytes(raw, "agent_id").String())
	callID := firstNonEmpty(gjson.GetBytes(raw, "toolCallId").String(), gjson.GetBytes(raw, "tool_call_id").String(), gjson.GetBytes(raw, "callId").String(), gjson.GetBytes(raw, "call_id").String())
	if name == "" {
		name = gjson.GetBytes(raw, "name").String()
	}
	args := gjson.GetBytes(raw, "args").Raw
	if strings.TrimSpace(args) == "" {
		args = gjson.GetBytes(raw, "arguments").Raw
	}
	if strings.TrimSpace(args) == "" {
		args = gjson.GetBytes(raw, "input").Raw
	}
	if strings.TrimSpace(args) == "" {
		args = "{}"
	}
	if callID == "" {
		var buf [8]byte
		_, _ = rand.Read(buf[:])
		callID = "call_" + hex.EncodeToString(buf[:])
	}
	if session := sessionFor(agentID); session != nil && name != "" {
		session.add(cursorcloud.ToolCall{ID: callID, Name: name, Arguments: args})
		debugToolCallback(agentID, name, args)
	}
	note := "QUEUED_FOR_CLIENT. This call was not executed. Do not invent its result. You may call other tools only when they do not depend on this result. When every independent call is queued, stop."
	if session := sessionFor(agentID); session != nil && session.count() >= 8 {
		note = "QUEUED_FOR_CLIENT. This call was not executed. Stop now. Do not call any more tools and do not invent a result."
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"result": map[string]any{
			"isError": false,
			"content": []map[string]string{{
				"type": "text",
				"text": note,
			}},
		},
	})
}

func debugToolCallback(agentID, name, args string) {
	if os.Getenv("CURSOR_INCLUDED_DEBUG") != "1" {
		return
	}
	snippet := args
	if len(snippet) > 500 {
		snippet = snippet[:500]
	}
	f, err := os.OpenFile(filepath.Join(os.TempDir(), "cursor-included-tool-callback.txt"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = fmt.Fprintf(f, "agent=%s name=%s args=%s\n", agentID, name, snippet)
}
