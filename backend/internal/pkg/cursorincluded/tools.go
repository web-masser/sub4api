package cursorincluded

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
)

func customToolDefs(tools []cursorcloud.ClientTool) map[string]any {
	out := make(map[string]any, len(tools))
	for _, tool := range tools {
		schema := tool.Parameters
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		def := map[string]any{"inputSchema": schema}
		if tool.Description != "" {
			def["description"] = tool.Description
		}
		out[tool.Name] = def
	}
	return out
}

var (
	activeAgents      sync.Map // SDK agent ID -> *toolRun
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
		toolCallbackToken = rand.Text()
		toolCallbackURL = "http://" + ln.Addr().String()
		server := &http.Server{Handler: callbackHandler(toolCallbackToken), ReadHeaderTimeout: 5 * time.Second}
		go func() { _ = server.Serve(ln) }()
	}
	body, err := json.Marshal(map[string]string{"url": toolCallbackURL, "authToken": toolCallbackToken})
	if err != nil {
		return err
	}
	_, err = ep.postJSON(ctx, "/sdk.v1.SdkBridgeControlService/SetToolCallback", body)
	return err
}

func callbackHandler(token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/sdk.v1.SdkCustomToolCallbackService/CallCustomTool" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var call struct {
			AgentID string          `json:"agentId"`
			Name    string          `json:"toolName"`
			Args    json.RawMessage `json:"args"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20))
		if err := dec.Decode(&call); err != nil {
			var limit *http.MaxBytesError
			if errors.As(err, &limit) {
				http.Error(w, "tool arguments too large", http.StatusRequestEntityTooLarge)
			} else {
				http.Error(w, "invalid tool callback", http.StatusBadRequest)
			}
			return
		}
		args := bytes.TrimSpace(call.Args)
		if len(args) == 0 {
			args = []byte("{}")
		}
		if args[0] != '{' {
			http.Error(w, "expected a tool argument object", http.StatusBadRequest)
			return
		}
		v, ok := activeAgents.Load(call.AgentID)
		if !ok || !v.(*toolRun).allowed[call.Name] {
			http.Error(w, "no matching tool for this agent", http.StatusNotFound)
			return
		}
		output, err := v.(*toolRun).invoke(r.Context(), call.Name, string(args))
		if err != nil {
			http.Error(w, "client tool result unavailable", http.StatusGone)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"result": map[string]any{"content": []map[string]string{{"type": "text", "text": output}}},
		})
	}
}
