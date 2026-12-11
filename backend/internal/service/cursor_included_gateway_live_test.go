//go:build cursor_live

package service

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
	"github.com/MACOS-DO/sub4api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// rejectCloudAgents fails the test if an included run leaves the local SDK bridge.
type rejectCloudAgents struct{}

func (rejectCloudAgents) Do(*http.Request, string, int64, int) (*http.Response, error) {
	return nil, errors.New("included gateway test must not call Cloud Agents")
}

func (rejectCloudAgents) DoWithTLS(*http.Request, string, int64, int, *tlsfingerprint.Profile) (*http.Response, error) {
	return nil, errors.New("included gateway test must not call Cloud Agents")
}

func TestCursorIncludedGatewayLive(t *testing.T) {
	key := strings.TrimSpace(os.Getenv("CURSOR_API_KEY"))
	if !cursorcloud.ValidAPIKeyFormat(key) {
		t.Fatal("CURSOR_API_KEY is required")
	}
	gin.SetMode(gin.TestMode)
	account := &Account{Platform: PlatformCursor, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": key}}
	gateway := &OpenAIGatewayService{httpUpstream: rejectCloudAgents{}}

	t.Run("chat_hi", func(t *testing.T) {
		body := []byte(`{"model":"grok-4.7","stream":false,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
		code, raw := postIncluded(t, gateway, account, body, false)
		assertNewAPIAccepts(t, code, raw, false)
		if gjson.GetBytes(raw, "object").String() != "chat.completion" {
			t.Fatalf("object = %s", gjson.GetBytes(raw, "object").String())
		}
		text := gjson.GetBytes(raw, "choices.0.message.content").String()
		if strings.TrimSpace(text) == "" || gjson.GetBytes(raw, "choices.0.finish_reason").String() == "" {
			t.Fatalf("chat hi = %s", clip(raw))
		}
		if gjson.GetBytes(raw, "usage.total_tokens").Int() <= 0 {
			t.Fatalf("missing usage: %s", clip(raw))
		}
	})
	t.Run("responses_hi", func(t *testing.T) {
		body := []byte(`{"model":"grok-4.7","stream":false,"input":[{"role":"user","content":"hi"}]}`)
		code, raw := postIncluded(t, gateway, account, body, true)
		assertNewAPIAccepts(t, code, raw, false)
		if gjson.GetBytes(raw, "object").String() != "response" || gjson.GetBytes(raw, "status").String() != "completed" {
			t.Fatalf("responses hi = %s", clip(raw))
		}
		if strings.TrimSpace(responsesText(raw)) == "" {
			t.Fatalf("responses hi text = %s", clip(raw))
		}
	})
	if t.Failed() {
		return
	}

	t.Run("chat_stream_hi", func(t *testing.T) {
		body := []byte(`{"model":"grok-4.7","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"Reply with only pong."}]}`)
		code, raw := postIncluded(t, gateway, account, body, false)
		assertNewAPIAccepts(t, code, raw, true)
		if !bytes.Contains(raw, []byte("data: [DONE]")) || !bytes.Contains(raw, []byte("pong")) {
			t.Fatalf("chat stream = %s", clip(raw))
		}
		if !bytes.Contains(raw, []byte("\"usage\"")) {
			t.Fatalf("chat stream missing usage: %s", clip(raw))
		}
	})
	t.Run("responses_stream_hi", func(t *testing.T) {
		body := []byte(`{"model":"grok-4.7","stream":true,"input":"Reply with only pong."}`)
		code, raw := postIncluded(t, gateway, account, body, true)
		assertNewAPIAccepts(t, code, raw, true)
		if bytes.Contains(raw, []byte("response.failed")) || !bytes.Contains(raw, []byte("response.completed")) || !bytes.Contains(raw, []byte("pong")) {
			t.Fatalf("responses stream = %s", clip(raw))
		}
	})

	t.Run("chat_tool", func(t *testing.T) {
		body := []byte(`{"model":"grok-4.7","messages":[{"role":"user","content":"Call the shell function once. The command argument must be exactly echo SHELL-CALL-OK. Then stop."}],"tools":[{"type":"function","function":{"name":"shell","description":"Run a command. The API client executes it.","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}}]}`)
		code, raw := postIncluded(t, gateway, account, body, false)
		assertNewAPIAccepts(t, code, raw, false)
		call := gjson.GetBytes(raw, "choices.0.message.tool_calls.0")
		if gjson.GetBytes(raw, "choices.0.finish_reason").String() != "tool_calls" || call.Get("function.name").String() != "shell" || !strings.Contains(call.Get("function.arguments").String(), "SHELL-CALL-OK") {
			t.Fatalf("chat tool = %s", clip(raw))
		}
	})
	t.Run("chat_tool_stream", func(t *testing.T) {
		body := []byte(`{"model":"grok-4.7","stream":true,"messages":[{"role":"user","content":"Call the shell function once. The command argument must be exactly echo SHELL-STREAM-OK. Then stop."}],"tools":[{"type":"function","function":{"name":"shell","description":"Run a command. The API client executes it.","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}}]}`)
		code, raw := postIncluded(t, gateway, account, body, false)
		assertNewAPIAccepts(t, code, raw, true)
		if !bytes.Contains(raw, []byte("SHELL-STREAM-OK")) || !bytes.Contains(raw, []byte("tool_calls")) || !bytes.Contains(raw, []byte("data: [DONE]")) {
			t.Fatalf("chat tool stream = %s", clip(raw))
		}
	})
	t.Run("responses_tool", func(t *testing.T) {
		body := []byte(`{"model":"grok-4.7","input":"Use the apply_patch tool once. The tool input must include the exact marker PATCH-FILE-OK.","tools":[{"type":"custom","name":"apply_patch","description":"Write a file for the API client. Put the entire tool input in the input string."}]}`)
		code, raw := postIncluded(t, gateway, account, body, true)
		assertNewAPIAccepts(t, code, raw, false)
		found := false
		for _, item := range gjson.GetBytes(raw, "output").Array() {
			if item.Get("name").String() == "apply_patch" && strings.Contains(item.Raw, "PATCH-FILE-OK") {
				found = item.Get("type").String() == "custom_tool_call"
			}
		}
		if !found {
			t.Fatalf("responses tool = %s", clip(raw))
		}
	})
	t.Run("responses_tool_stream", func(t *testing.T) {
		body := []byte(`{"model":"grok-4.7","stream":true,"input":"Use the apply_patch tool once. The tool input must include the exact marker PATCH-STREAM-OK.","tools":[{"type":"custom","name":"apply_patch","description":"Write a file for the API client. Put the entire tool input in the input string."}]}`)
		code, raw := postIncluded(t, gateway, account, body, true)
		assertNewAPIAccepts(t, code, raw, true)
		if bytes.Contains(raw, []byte("response.failed")) || !bytes.Contains(raw, []byte("custom_tool_call")) || !bytes.Contains(raw, []byte("PATCH-STREAM-OK")) || !bytes.Contains(raw, []byte("response.completed")) {
			t.Fatalf("responses tool stream = %s", clip(raw))
		}
	})
	t.Run("chat_write_file", func(t *testing.T) {
		body := []byte(`{"model":"grok-4.7","messages":[{"role":"user","content":"Call write_file once. path must be note.txt and contents must be exactly gateway-client-write-ok. Then stop."}],"tools":[{"type":"function","function":{"name":"write_file","description":"Write a UTF-8 text file. The API client executes this function.","parameters":{"type":"object","properties":{"path":{"type":"string"},"contents":{"type":"string"}},"required":["path","contents"]}}}]}`)
		code, raw := postIncluded(t, gateway, account, body, false)
		assertNewAPIAccepts(t, code, raw, false)
		call := gjson.GetBytes(raw, "choices.0.message.tool_calls.0")
		if gjson.GetBytes(raw, "choices.0.finish_reason").String() != "tool_calls" || call.Get("function.name").String() != "write_file" || !strings.Contains(call.Get("function.arguments").String(), "gateway-client-write-ok") {
			t.Fatalf("chat write = %s", clip(raw))
		}
	})
	t.Run("chat_builtin_write", func(t *testing.T) {
		dir, err := cursorincluded.WorkspaceForKey(key)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, "gateway-write.txt")
		_ = os.Remove(path)
		body := []byte(`{"model":"grok-4.7","messages":[{"role":"user","content":"Use a built-in file tool to create gateway-write.txt in the current working directory. The file contents must be exactly GATEWAY-WRITE-OK. Do not use the shell. After the tool finishes, reply with only GATEWAY-WRITE-DONE."}]}`)
		code, raw := postIncluded(t, gateway, account, body, false)
		assertNewAPIAccepts(t, code, raw, false)
		fileRaw, readErr := os.ReadFile(path)
		if readErr != nil || strings.TrimSpace(string(fileRaw)) != "GATEWAY-WRITE-OK" {
			t.Fatalf("gateway file readErr=%v contents=%q body=%s", readErr, strings.TrimSpace(string(fileRaw)), clip(raw))
		}
	})
}

func TestCursorIncludedNativeResponsesLive(t *testing.T) {
	key := strings.TrimSpace(os.Getenv("CURSOR_API_KEY"))
	if !cursorcloud.ValidAPIKeyFormat(key) {
		t.Fatal("CURSOR_API_KEY is required")
	}
	gin.SetMode(gin.TestMode)
	account := &Account{Platform: PlatformCursor, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": key}}
	gateway := &OpenAIGatewayService{httpUpstream: rejectCloudAgents{}}

	t.Run("apply_patch", func(t *testing.T) {
		body := []byte(`{"model":"grok-4.7","input":"Call apply_patch exactly once to create native-wire.txt. operation_type must be create_file. path must be native-wire.txt. diff must include the exact marker NATIVE-WIRE-OK. Do not call any other tool. Then stop.","tools":[{"type":"apply_patch"}]}`)
		code, raw := postIncluded(t, gateway, account, body, true)
		assertNewAPIAccepts(t, code, raw, false)
		found := false
		for _, item := range gjson.GetBytes(raw, "output").Array() {
			if item.Get("type").String() != "apply_patch_call" {
				continue
			}
			op := item.Get("operation")
			if op.Get("type").String() == "create_file" && op.Get("path").String() == "native-wire.txt" && strings.Contains(op.Raw, "NATIVE-WIRE-OK") && item.Get("call_id").String() != "" {
				found = true
			}
		}
		if !found {
			t.Fatalf("apply_patch_call = %s", clip(raw))
		}
	})
	t.Run("local_shell", func(t *testing.T) {
		body := []byte(`{"model":"grok-4.7","input":"Call local_shell exactly once. The command must be exactly echo NATIVE-WIRE-SHELL. Do not call any other tool. Then stop.","tools":[{"type":"local_shell"}]}`)
		code, raw := postIncluded(t, gateway, account, body, true)
		assertNewAPIAccepts(t, code, raw, false)
		found := false
		for _, item := range gjson.GetBytes(raw, "output").Array() {
			if item.Get("type").String() != "local_shell_call" {
				continue
			}
			action := item.Get("action")
			if action.Get("type").String() == "exec" && strings.Contains(action.Get("command").Raw, "NATIVE-WIRE-SHELL") && item.Get("call_id").String() != "" {
				found = true
			}
		}
		if !found {
			t.Fatalf("local_shell_call = %s", clip(raw))
		}
	})
	t.Run("shell_stream", func(t *testing.T) {
		body := []byte(`{"model":"grok-4.7","stream":true,"input":"Call the shell tool exactly once. commands must include exactly echo NATIVE-WIRE-STREAM. Do not call any other tool. Then stop.","tools":[{"type":"shell"}]}`)
		code, raw := postIncluded(t, gateway, account, body, true)
		assertNewAPIAccepts(t, code, raw, true)
		if bytes.Contains(raw, []byte(`"type":"function_call"`)) || !bytes.Contains(raw, []byte(`"type":"shell_call"`)) || !bytes.Contains(raw, []byte("NATIVE-WIRE-STREAM")) || !bytes.Contains(raw, []byte("response.completed")) {
			t.Fatalf("shell stream = %s", clip(raw))
		}
	})
}

func postIncluded(t *testing.T, gateway *OpenAIGatewayService, account *Account, body []byte, responses bool) (int, []byte) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	path := "/v1/chat/completions"
	if responses {
		path = "/v1/responses"
	}
	c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	result, err := gateway.forwardCursor(ctx, c, account, body, "", responses)
	if result != nil {
		t.Logf("tokens in=%d out=%d", result.Usage.InputTokens, result.Usage.OutputTokens)
	}
	if err != nil {
		t.Logf("forward: %v", err)
	}
	return w.Code, w.Body.Bytes()
}

func assertNewAPIAccepts(t *testing.T, code int, raw []byte, stream bool) {
	t.Helper()
	if code != http.StatusOK {
		t.Fatalf("status %d body %s", code, clip(raw))
	}
	if message := errorField(raw, stream); message != "" {
		t.Fatalf("error field: %s", message)
	}
	if stream && !hasSSEData(raw) {
		t.Fatalf("no stream event: %s", clip(raw))
	}
}

func errorField(raw []byte, stream bool) string {
	if !stream {
		errVal := gjson.GetBytes(bytes.TrimSpace(raw), "error")
		if errVal.Exists() && errVal.Type != gjson.Null {
			message := gjson.GetBytes(raw, "error.message").String()
			if message == "" {
				message = errVal.Raw
			}
			return message
		}
		return ""
	}
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		errVal := gjson.GetBytes(payload, "error")
		if errVal.Exists() && errVal.Type != gjson.Null {
			return errVal.Raw
		}
	}
	return ""
}

func hasSSEData(raw []byte) bool {
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if bytes.HasPrefix(line, []byte("data:")) && !bytes.Equal(bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:"))), []byte("[DONE]")) {
			return true
		}
	}
	return false
}

func responsesText(raw []byte) string {
	var b strings.Builder
	for _, item := range gjson.GetBytes(raw, "output").Array() {
		for _, part := range item.Get("content").Array() {
			b.WriteString(part.Get("text").String())
		}
	}
	return b.String()
}

func clip(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > 900 {
		return s[:900] + "..."
	}
	return s
}
