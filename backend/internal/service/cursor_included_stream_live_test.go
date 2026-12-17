//go:build cursor_live

package service

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

func TestCursorIncludedStreamsThinkingAndText(t *testing.T) {
	key := strings.TrimSpace(os.Getenv("CURSOR_API_KEY"))
	if !cursorcloud.ValidAPIKeyFormat(key) {
		t.Fatal("CURSOR_API_KEY is required")
	}
	gin.SetMode(gin.TestMode)
	account := &Account{Platform: PlatformCursor, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": key}}
	gateway := &OpenAIGatewayService{cursorKeyStore: newTestCursorStore(), httpUpstream: rejectCloudAgents{}}
	prompt := "Think briefly about 20+22. Then reply with the equation and the result, including 42."
	t.Run("responses", func(t *testing.T) {
		body := []byte(fmt.Sprintf(`{"model":"grok-4.7","stream":true,"input":%q}`, prompt))
		w := &stampWriter{h: make(http.Header)}
		code, raw := postIncludedWriter(t, gateway, account, body, true, w)
		assertNewAPIAccepts(t, code, raw, true)
		assertResponsesStream(t, raw, w)
	})
	t.Run("chat", func(t *testing.T) {
		body := []byte(fmt.Sprintf(`{"model":"grok-4.7","stream":true,"messages":[{"role":"user","content":%q}]}`, prompt))
		w := &stampWriter{h: make(http.Header)}
		code, raw := postIncludedWriter(t, gateway, account, body, false, w)
		assertNewAPIAccepts(t, code, raw, true)
		assertChatStream(t, raw, w)
	})
}

func postIncludedWriter(t *testing.T, gateway *OpenAIGatewayService, account *Account, body []byte, responses bool, w http.ResponseWriter) (int, []byte) {
	t.Helper()
	c, _ := gin.CreateTestContext(w)
	path := "/v1/chat/completions"
	if responses {
		path = "/v1/responses"
	}
	c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	_, err := gateway.forwardCursor(ctx, c, account, body, "", responses)
	if err != nil {
		t.Logf("forward: %v", err)
	}
	sw := w.(*stampWriter)
	if sw.code == 0 {
		sw.code = http.StatusOK
	}
	return sw.code, sw.buf.Bytes()
}

type stampWriter struct {
	h     http.Header
	code  int
	buf   bytes.Buffer
	mu    sync.Mutex
	marks []time.Time
}

func (w *stampWriter) Header() http.Header { return w.h }
func (w *stampWriter) WriteHeader(code int) {
	if w.code == 0 {
		w.code = code
	}
}
func (w *stampWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.code == 0 {
		w.code = http.StatusOK
	}
	if bytes.Contains(p, []byte("reasoning_summary_text.delta")) || bytes.Contains(p, []byte("output_text.delta")) || bytes.Contains(p, []byte("reasoning_content")) || bytes.Contains(p, []byte(`"content"`)) {
		w.marks = append(w.marks, time.Now())
	}
	return w.buf.Write(p)
}
func (w *stampWriter) Flush() {}

func assertResponsesStream(t *testing.T, raw []byte, w *stampWriter) {
	t.Helper()
	var types []string
	var reasonDeltas []string
	var textDeltas []string
	var reasonDone, textDone string
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		if len(payload) == 0 {
			continue
		}
		typ := gjson.GetBytes(payload, "type").String()
		types = append(types, typ)
		switch typ {
		case "response.reasoning_summary_text.delta":
			reasonDeltas = append(reasonDeltas, gjson.GetBytes(payload, "delta").String())
		case "response.reasoning_summary_text.done":
			reasonDone = gjson.GetBytes(payload, "text").String()
		case "response.output_text.delta":
			textDeltas = append(textDeltas, gjson.GetBytes(payload, "delta").String())
		case "response.output_text.done":
			textDone = gjson.GetBytes(payload, "text").String()
		}
	}
	part := streamEventIndex(types, "response.reasoning_summary_part.added")
	firstReason := streamEventIndex(types, "response.reasoning_summary_text.delta")
	if part < 0 || firstReason < 0 || part > firstReason {
		t.Fatalf("reasoning part was not opened before deltas: %v", types)
	}
	if strings.Join(reasonDeltas, "") == "" || strings.Join(reasonDeltas, "") != reasonDone {
		t.Fatalf("reasoning deltas=%q done=%q", strings.Join(reasonDeltas, ""), reasonDone)
	}
	if !strings.Contains(textDone, "42") {
		t.Fatalf("text done = %q", textDone)
	}
	if strings.Join(textDeltas, "") != textDone {
		t.Fatalf("text duplicated or truncated deltas=%q done=%q", strings.Join(textDeltas, ""), textDone)
	}
	if len(textDeltas) < 2 && len(reasonDeltas) < 2 {
		t.Fatalf("not incremental: text=%d reason=%d", len(textDeltas), len(reasonDeltas))
	}
	assertSpread(t, w)
}

func assertChatStream(t *testing.T, raw []byte, w *stampWriter) {
	t.Helper()
	var reason, text strings.Builder
	reasonN, textN := 0, 0
	for _, line := range bytes.Split(raw, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		if len(payload) == 0 || bytes.Equal(payload, []byte("[DONE]")) {
			continue
		}
		delta := gjson.GetBytes(payload, "choices.0.delta")
		if !delta.Exists() {
			continue
		}
		if r := delta.Get("reasoning_content").String(); r != "" {
			if delta.Get("reasoning").String() != r {
				t.Fatalf("chat reasoning fields diverged: %s", payload)
			}
			reason.WriteString(r)
			reasonN++
		}
		if c := delta.Get("content").String(); c != "" {
			text.WriteString(c)
			textN++
		}
	}
	if reasonN == 0 || reason.Len() == 0 {
		t.Fatal("chat stream missing reasoning_content")
	}
	if !strings.Contains(text.String(), "42") {
		t.Fatalf("chat text = %q", text.String())
	}
	if textN < 2 && reasonN < 2 {
		t.Fatalf("chat stream not incremental text=%d reason=%d", textN, reasonN)
	}
	assertSpread(t, w)
}

func assertSpread(t *testing.T, w *stampWriter) {
	t.Helper()
	if len(w.marks) < 2 {
		t.Fatalf("delta writes = %d", len(w.marks))
	}
	span := w.marks[len(w.marks)-1].Sub(w.marks[0])
	t.Logf("delta writes=%d span=%s", len(w.marks), span)
	if span < 150*time.Millisecond {
		t.Fatalf("deltas were written together in %s; the client would see one burst", span)
	}
}

func streamEventIndex(items []string, want string) int {
	for i, item := range items {
		if item == want {
			return i
		}
	}
	return -1
}
