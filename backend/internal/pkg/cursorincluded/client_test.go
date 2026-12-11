package cursorincluded

import (
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
)

func TestUsesIncludedOnlyForFirstPartyGrok(t *testing.T) {
	for _, model := range []string{"grok-4.7", "grok-4.6", "Grok-4.5"} {
		if !UsesIncluded(model) {
			t.Fatalf("%s should use the included channel", model)
		}
	}
	if UsesIncluded("composer-2.5") || UsesIncluded("claude-opus-4.5") {
		t.Fatal("third-party and composer models stay off this switch")
	}
	params := IncludedParams("grok-4.7")
	if len(params) != 3 || params[0].Value != "256k" || params[1].Value != "medium" || params[2].Value != "false" {
		t.Fatalf("grok-4.7 included params = %+v", params)
	}
}

func TestOverlappingBuiltinsUsesDocumentedNames(t *testing.T) {
	deny := func(names ...string) string {
		tools := make([]cursorcloud.ClientTool, len(names))
		for i, name := range names {
			tools[i] = cursorcloud.ClientTool{Name: name}
		}
		return strings.Join(overlappingBuiltins(tools), ",")
	}
	if got := deny("search_replace"); got != "edit,delete,applyAgentDiff,generateImage,task,writeCanvas" {
		t.Fatalf("search_replace = %s", got)
	}
	if got := deny("Write"); got != "edit,delete,applyAgentDiff,generateImage,task,writeCanvas" {
		t.Fatalf("Write = %s", got)
	}
	if got := deny("WriteFile"); got != "edit,delete,applyAgentDiff,generateImage,task,writeCanvas" {
		t.Fatalf("WriteFile = %s", got)
	}
	if got := deny("EditNotebook"); got != "edit,delete,applyAgentDiff,generateImage,task,writeCanvas" {
		t.Fatalf("EditNotebook = %s", got)
	}
	if got := deny("read_file"); got != "read" {
		t.Fatalf("read_file = %s", got)
	}
	if got := deny("grep_search", "list_dir"); got != "grep,ls" {
		t.Fatalf("search tools = %s", got)
	}
	if got := deny("run_terminal_cmd"); got != "shell,execute,await,task" {
		t.Fatalf("run_terminal_cmd = %s", got)
	}
	if got := deny("RunTerminalCmd"); got != "shell,execute,await,task" {
		t.Fatalf("RunTerminalCmd = %s", got)
	}
	if got := deny("AwaitShell"); got != "shell,execute,await,task" {
		t.Fatalf("AwaitShell = %s", got)
	}
	if got := deny("SemanticSearch"); got != "semSearch" {
		t.Fatalf("SemanticSearch = %s", got)
	}
	if got := deny("write_to_file", "execute_command"); got != "edit,delete,applyAgentDiff,generateImage,task,writeCanvas,shell,execute,await" {
		t.Fatalf("client file and shell = %s", got)
	}
	if got := deny("TodoWrite", "Task", "ReadLints"); got != "updateTodos,readLints,task" {
		t.Fatalf("documented extras = %s", got)
	}
	if got := deny("echo_token"); got != "" {
		t.Fatalf("plain function = %s", got)
	}
	got := strings.Join(overlappingBuiltins([]cursorcloud.ClientTool{{
		Name: "patcher",
		Kind: "apply_patch",
	}}), ",")
	if got != "edit,delete,applyAgentDiff,generateImage,task,writeCanvas" {
		t.Fatalf("apply_patch kind = %s", got)
	}
}

func TestDisjointUsageTreatsSDKInputAsIncludingCache(t *testing.T) {
	usage, ok := disjointUsage(5447, 31, 2688, 0, 5478)
	if !ok {
		t.Fatal("expected the live SDK usage shape to normalize")
	}
	if usage.InputTokens != 2759 || usage.OutputTokens != 31 || usage.CacheReadTokens != 2688 || usage.TotalTokens != 5478 {
		t.Fatalf("normalized usage = %+v", usage)
	}
}

func TestRunAtReturnsFinalTextAndUsage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			http.Error(w, "missing token", http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/sdk.v1.SdkAgentService/CreateAgent":
			if !strings.Contains(string(body), "\"context\"") || !strings.Contains(string(body), "256k") {
				t.Errorf("create body missing included params: %s", body)
			}
			if strings.Contains(string(body), "\"tools\"") {
				t.Errorf("default run restricted the SDK toolset and dropped write: %s", body)
			}
			if strings.Contains(string(body), "500k") {
				t.Errorf("caller params escaped the included pin: %s", body)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"agentId":"agent-1","model":{"id":"grok-4.7"}}`))
		case "/sdk.v1.SdkAgentService/Send":
			w.Header().Set("Content-Type", "application/connect+json")
			writeFrame(w, 0, []byte(`{"sdkMessage":{"type":"assistant","message":{"message":{"content":[{"type":"text","text":"ok"}]}}}}`))
			writeFrame(w, 0, []byte(`{"result":{"runId":"run-1","status":"RUN_LIFECYCLE_STATUS_FINISHED","result":{"runId":"run-1","status":"RUN_LIFECYCLE_STATUS_FINISHED","result":"ok","usage":{"inputTokens":"10","outputTokens":"2","cacheReadTokens":"4","cacheWriteTokens":"0","totalTokens":"12"}}}}`))
			writeFrame(w, 0x02, []byte(`{}`))
		case "/sdk.v1.SdkAgentService/CloseAgent":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	run, usage, err := runAt(context.Background(), bridgeEndpoint{url: srv.URL, token: "bridge-token", http: srv.Client()}, "secret", cursorcloud.CreateAgentRequest{
		Prompt: cursorcloud.Prompt{Text: "USER:\nhi"},
		Model: &cursorcloud.ModelSelection{ID: "grok-4.7", Params: []cursorcloud.ModelParam{
			{ID: "context", Value: "500k"},
			{ID: "fast", Value: "true"},
		}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "FINISHED" || run.Result == nil || *run.Result != "ok" || run.ID != "run-1" {
		t.Fatalf("run = %+v", run)
	}
	if usage == nil || usage.TotalTokens != 12 || usage.OutputTokens != 2 || usage.CacheReadTokens != 4 {
		t.Fatalf("usage = %+v", usage)
	}
}

func TestRunAtKeepsClientToolsAndCanDisableBuiltins(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/sdk.v1.SdkAgentService/CreateAgent" {
			raw := string(body)
			switch {
			case strings.Contains(raw, "write_file"):
				if !strings.Contains(raw, "customTools") || strings.Contains(raw, "\"names\"") {
					t.Errorf("client tools replaced the default toolset and dropped write: %s", raw)
				}
				if !strings.Contains(raw, "\"disallowedTools\"") || !strings.Contains(raw, "\"edit\"") || !strings.Contains(raw, "\"delete\"") {
					t.Errorf("file tool left the built-in editor enabled: %s", raw)
				}
				if strings.Contains(raw, "\"shell\"") || strings.Contains(raw, "\"execute\"") {
					t.Errorf("file tool also removed shell: %s", raw)
				}
			default:
				if !strings.Contains(raw, "\"names\":[]") {
					t.Errorf("disabled tools = %s", raw)
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"agentId":"agent-1"}`))
			return
		}
		if r.URL.Path == "/sdk.v1.SdkAgentService/Send" {
			w.Header().Set("Content-Type", "application/connect+json")
			writeFrame(w, 0, []byte(`{"result":{"runId":"run-1","status":"RUN_LIFECYCLE_STATUS_FINISHED","result":{"runId":"run-1","status":"RUN_LIFECYCLE_STATUS_FINISHED","result":"ok","usage":{"inputTokens":"10","outputTokens":"2","cacheReadTokens":"4","cacheWriteTokens":"0","totalTokens":"12"}}}}`))
			writeFrame(w, 0x02, []byte(`{}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	ep := bridgeEndpoint{url: srv.URL, token: "bridge-token", http: srv.Client()}
	base := cursorcloud.CreateAgentRequest{
		Prompt: cursorcloud.Prompt{Text: "USER:\nhi"},
		Model:  &cursorcloud.ModelSelection{ID: "grok-4.7"},
	}
	client := base
	client.Tools = []cursorcloud.ClientTool{{
		Name:        "write_file",
		Description: "Write a file",
		Parameters:  []byte(`{"type":"object","properties":{"path":{"type":"string"}}}`),
	}}
	if _, _, err := runAt(context.Background(), ep, "secret", client, nil); err != nil {
		t.Fatal(err)
	}
	disabled := base
	disabled.DisableLocalTools = true
	if _, _, err := runAt(context.Background(), ep, "secret", disabled, nil); err != nil {
		t.Fatal(err)
	}
}

func writeFrame(w http.ResponseWriter, flags byte, payload []byte) {
	hdr := []byte{flags, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(payload)))
	_, _ = w.Write(hdr)
	_, _ = w.Write(payload)
}

func TestRecordStreamToolCallsKeepsClientToolsOnly(t *testing.T) {
	beginToolSession("agent-stream")
	defer endToolSession("agent-stream")
	frames := [][]byte{
		[]byte(`{"sdkMessage":{"type":"tool_call","message":{"name":"write_file","call_id":"call_stream","status":"running","args":{"path":"note.txt","contents":"stream-ok"}}}}`),
		[]byte(`{"sdkMessage":{"type":"tool_call","message":{"name":"write_file","call_id":"call_stream","status":"completed","args":{"contents":"stream-ok-final","path":"note.txt"}}}}`),
		[]byte(`{"sdkMessage":{"type":"tool_call","message":{"name":"write","call_id":"call_local","status":"completed","args":{"path":"note.txt","contents":"local"}}}}`),
		[]byte(`{"sdkMessage":{"type":"assistant","message":{"message":{"content":[{"type":"tool_use","id":"call_patch","name":"apply_patch","input":{"input":"PATCH"}}]}}}}`),
	}
	tools := []cursorcloud.ClientTool{{Name: "write_file"}, {Name: "apply_patch"}}
	recordStreamToolCalls("agent-stream", frames, tools)
	calls := toolCallsFor("agent-stream")
	if len(calls) != 2 {
		t.Fatalf("calls = %+v", calls)
	}
	if calls[0].Name != "write_file" || calls[0].ID != "call_stream" || !strings.Contains(calls[0].Arguments, "stream-ok-final") {
		t.Fatalf("write_file = %+v", calls[0])
	}
	if calls[1].Name != "apply_patch" || !strings.Contains(calls[1].Arguments, "PATCH") {
		t.Fatalf("apply_patch = %+v", calls[1])
	}
}
