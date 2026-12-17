//go:build cursor_live

package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
)

// Exercise an editor, not just a model response: only the HTTP client owns
// README.md. Neither the old heading nor the paragraph to preserve is sent in
// the initial prompt. No tool names, system messages or forced tool_choice.
func TestCursorIncludedEditorLive(t *testing.T) {
	key := strings.TrimSpace(os.Getenv("CURSOR_API_KEY"))
	if key == "" {
		t.Fatal("set CURSOR_API_KEY for this opt-in test")
	}
	gin.SetMode(gin.TestMode)
	acct := &Account{Platform: PlatformCursor, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": key}}
	gw := &OpenAIGatewayService{cursorKeyStore: newTestCursorStore(), httpUpstream: rejectCloudAgents{}}
	router := gin.New()
	for _, path := range []string{"/v1/chat/completions", "/v1/responses"} {
		router.POST(path, func(c *gin.Context) {
			body, err := io.ReadAll(c.Request.Body)
			if err != nil {
				c.AbortWithStatus(http.StatusBadRequest)
				return
			}
			_, _ = gw.forwardCursor(c.Request.Context(), c, acct, body, "", c.Request.URL.Path == "/v1/responses")
		})
	}
	srv := httptest.NewServer(router)
	defer srv.Close()
	for _, route := range []string{"chat/completions", "responses"} {
		t.Run(strings.ReplaceAll(route, "/", "_"), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			responses := route == "responses"
			path := filepath.Join(t.TempDir(), "README.md")
			paragraph := "Installation reference: " + uuid.NewString() + ".\n"
			old := "# Old " + uuid.NewString() + "\n\n" + paragraph
			want := "# Getting Started\n\n" + paragraph
			if err := os.WriteFile(path, []byte(old), 0600); err != nil {
				t.Fatal(err)
			}
			prompt := "请把 README.md 的一级标题改成 Getting Started，保留文件里其余内容不变，并保存。"
			history := []any{map[string]string{"role": "user", "content": prompt}}
			tools := []any{}
			for _, name := range []string{"read_file", "write_file"} {
				props := map[string]any{"path": map[string]string{"type": "string"}}
				required, desc := []string{"path"}, "Read a UTF-8 file in the editor workspace."
				if name == "write_file" {
					props["contents"] = map[string]string{"type": "string"}
					required, desc = append(required, "contents"), "Save the complete UTF-8 contents of a file in the editor workspace."
				}
				fn := map[string]any{"name": name, "description": desc, "parameters": map[string]any{"type": "object", "properties": props, "required": required}}
				if responses {
					fn["type"] = "function"
					tools = append(tools, fn)
				} else {
					tools = append(tools, map[string]any{"type": "function", "function": fn})
				}
			}
			var reads, writes int
			for turn := 1; turn <= 5; turn++ {
				body := map[string]any{"model": "grok-4.7", "stream": true, "tools": tools}
				if responses {
					body["input"] = history
				} else {
					body["messages"] = history
					body["stream_options"] = map[string]bool{"include_usage": true}
				}
				b, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				req, err := http.NewRequestWithContext(ctx, "POST", srv.URL+"/v1/"+route, bytes.NewReader(b))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Content-Type", "application/json")
				res, err := srv.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				calls, visible, usage := readEditorToolStream(t, res, responses)
				if len(calls) != 0 && usage <= 0 {
					t.Fatal("tool-call run is missing the real per-step usage needed for billing")
				}
				if len(calls) == 0 {
					got, err := os.ReadFile(path)
					if err != nil || reads == 0 || writes != 1 || string(got) != want || !visible {
						t.Fatalf("editor did not complete: turn=%d reads=%d writes=%d file_matches=%t visible_final_text=%t", turn, reads, writes, string(got) == want, visible)
					}
					t.Logf("%d turns: read=%d write=%d, client file verified, final text received", turn, reads, writes)
					return
				}
				var chatCalls []any
				for _, call := range calls {
					if responses {
						history = append(history, map[string]string{"type": "function_call", "call_id": call.id, "name": call.name, "arguments": call.args})
					} else {
						chatCalls = append(chatCalls, map[string]any{"type": "function", "id": call.id, "function": map[string]string{"name": call.name, "arguments": call.args}})
					}
				}
				if !responses {
					history = append(history, map[string]any{"role": "assistant", "content": nil, "tool_calls": chatCalls})
				}
				for _, call := range calls {
					if !json.Valid([]byte(call.args)) || filepath.Clean(gjson.Get(call.args, "path").String()) != "README.md" {
						t.Fatalf("turn %d: invalid arguments/target for %s", turn, call.name)
					}
					var output string
					switch call.name {
					case "read_file":
						data, err := os.ReadFile(path)
						if err != nil {
							t.Fatal(err)
						}
						reads++
						output = string(data)
					case "write_file":
						contents := gjson.Get(call.args, "contents").String()
						if reads == 0 || contents != want || writes != 0 {
							t.Fatalf("turn %d: refusing write: reads=%d writes=%d preserved=%t", turn, reads, writes, contents == want)
						}
						if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
							t.Fatal(err)
						}
						writes++
						output = "saved README.md"
					default:
						t.Fatalf("undeclared tool: %q", call.name)
					}
					t.Logf("turn %d: client executed %s", turn, call.name)
					if responses {
						history = append(history, map[string]string{"type": "function_call_output", "call_id": call.id, "output": output})
					} else {
						history = append(history, map[string]string{"role": "tool", "tool_call_id": call.id, "content": output})
					}
				}
			}
			t.Fatal("client did not receive a final answer within five turns")
		})
	}
}

type editorToolCall struct{ id, name, args string }

func readEditorToolStream(t *testing.T, res *http.Response, responses bool) ([]editorToolCall, bool, int64) {
	t.Helper()
	defer res.Body.Close()
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("expected SSE, HTTP %d", res.StatusCode)
	}
	var calls []editorToolCall
	var done, visible bool
	var usage int64
	var finish string
	r := bufio.NewScanner(res.Body)
	r.Buffer(make([]byte, 4096), 1<<20)
	for r.Scan() {
		data, ok := strings.CutPrefix(r.Text(), "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			if !responses {
				done = true
			}
			continue
		}
		j := gjson.Parse(data)
		if j.Get("error").Exists() || j.Get("type").String() == "response.failed" {
			t.Fatalf("stream error: %s %s", j.Get("error.message"), j.Get("response.error.message"))
		}
		if responses {
			if n := j.Get("response.usage.total_tokens").Int(); n > usage {
				usage = n
			}
			switch j.Get("type").String() {
			case "response.output_item.done":
				i := j.Get("item")
				if i.Get("type").String() == "function_call" {
					calls = append(calls, editorToolCall{i.Get("call_id").String(), i.Get("name").String(), i.Get("arguments").String()})
				}
			case "response.output_text.delta":
				visible = visible || j.Get("delta").String() != ""
			case "response.completed":
				done = j.Get("response.status").String() == "completed"
			}
		} else {
			if n := j.Get("usage.total_tokens").Int(); n > usage {
				usage = n
			}
			choice := j.Get("choices.0")
			visible = visible || choice.Get("delta.content").String() != ""
			if f := choice.Get("finish_reason").String(); f != "" {
				finish = f
			}
			for _, d := range choice.Get("delta.tool_calls").Array() {
				idx := d.Get("index").Int()
				if idx < 0 || idx > int64(len(calls)) {
					t.Fatalf("unexpected tool index: %d", idx)
				}
				if int(idx) == len(calls) {
					calls = append(calls, editorToolCall{})
				}
				c := &calls[idx]
				c.id += d.Get("id").String()
				c.name += d.Get("function.name").String()
				c.args += d.Get("function.arguments").String()
			}
		}
	}
	if err := r.Err(); err != nil {
		t.Fatal(err)
	}
	if !done || (!responses && (len(calls) > 0) != (finish == "tool_calls")) {
		t.Fatalf("invalid stream termination: done=%t finish=%q call_count=%d", done, finish, len(calls))
	}
	seen := map[string]bool{}
	for i, c := range calls {
		if c.id == "" || c.name == "" || seen[c.id] {
			t.Fatalf("invalid tool identity at index %d", i)
		}
		seen[c.id] = true
	}
	return calls, visible, usage
}
