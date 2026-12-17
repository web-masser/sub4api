//go:build cursor_live

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorcloud"
	"github.com/MACOS-DO/sub4api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// This opt-in test exercises the gateway adapter against the real upstream, not
// a deployed gateway's database, scheduler or inbound API key middleware.
// Never follow redirects with credentials. Never log headers or response bodies.
type cursorLiveTransport struct {
	t      *testing.T
	client *http.Client
	starts int
	// Use the exact creation acknowledgement once more for the same upstream
	// prompt to check the other OpenAI representation without buying another Run.
	replay       bool
	createBody   []byte
	createAck    []byte
	createStatus int
}

func (l *cursorLiveTransport) Do(r *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	if r.URL.Scheme != "https" || r.URL.Host != "api.cursor.com" || r.URL.User != nil || !HTTPUpstreamRedirectsDisabled(r.Context()) {
		return nil, errors.New("unexpected Cursor live-test destination or redirect policy")
	}
	create := r.Method == http.MethodPost && r.URL.Path == cursorcloud.AgentsPath
	if create {
		body, err := io.ReadAll(r.Body)
		r.Body.Close()
		if err != nil {
			return nil, err
		}
		if l.replay {
			if len(l.createAck) == 0 || !bytes.Equal(body, l.createBody) {
				return nil, errors.New("cannot reuse a create acknowledgement for a different request")
			}
			l.t.Log("reusing the real create acknowledgement; Run events and usage are fetched live, no second create sent")
			return &http.Response{StatusCode: l.createStatus, Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(l.createAck))}, nil
		}
		if l.starts != 0 || os.Getenv("CURSOR_LIVE_RUNS") != "1" {
			return nil, errors.New("Cursor live-test run budget exhausted")
		}
		l.starts++
		l.createBody = body
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	resp, err := l.client.Do(r)
	if err == nil {
		l.t.Logf("Cursor upstream %s: HTTP %d", r.Method, resp.StatusCode)
		if create && resp.StatusCode/100 == 2 {
			const maxAck = 1 << 20
			ack, readErr := io.ReadAll(io.LimitReader(resp.Body, maxAck+1))
			resp.Body.Close()
			if readErr != nil || len(ack) > maxAck || !json.Valid(ack) {
				return nil, errors.New("invalid live create acknowledgement; do not repeat POST")
			}
			l.createAck, l.createStatus = ack, resp.StatusCode
			resp.Body = io.NopCloser(bytes.NewReader(ack))
			l.t.Logf("created Run: %s, agent: %s", gjson.GetBytes(ack, "run.id"), gjson.GetBytes(ack, "agent.id"))
		}
	} else {
		var dns *net.DNSError
		var ne net.Error
		switch {
		case errors.As(err, &dns):
			l.t.Log("Cursor upstream: DNS lookup failed")
		case errors.As(err, &ne) && ne.Timeout():
			l.t.Log("Cursor upstream: network timeout")
		default:
			l.t.Log("Cursor upstream: HTTP transport failed before a response")
		}
	}
	return resp, err
}

func (l *cursorLiveTransport) DoWithTLS(r *http.Request, proxy string, accountID int64, concurrency int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return l.Do(r, proxy, accountID, concurrency)
}

func TestCursorCloudLive(t *testing.T) {
	key := os.Getenv("CURSOR_API_KEY")
	if !cursorcloud.ValidAPIKeyFormat(key) {
		t.Fatal("set CURSOR_API_KEY to the upstream account key")
	}
	up := &cursorLiveTransport{t: t, client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	defer up.client.CloseIdleConnections()
	account := &Account{Platform: PlatformCursor, Type: AccountTypeAPIKey, Credentials: map[string]any{"api_key": key}}
	gateway := &OpenAIGatewayService{cursorKeyStore: newTestCursorStore(), httpUpstream: up}
	client, err := cursorAccountClient(account, up, gateway.validateUpstreamBaseURL)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err = client.CheckKey(ctx); err != nil {
		t.Fatalf("GET /v1/me: %v; no Run submitted", err)
	}
	t.Log("GET /v1/me: authenticated (account details omitted)")
	models, err := client.Models(ctx)
	if err != nil {
		t.Fatalf("GET /v1/models: %v; no Run submitted", err)
	}
	if len(models.Items) == 0 || models.Items[0].ID == "" {
		t.Fatal("GET /v1/models: empty or invalid model catalog; no Run submitted")
	}
	t.Logf("GET /v1/models: %d model entries", len(models.Items))
	if os.Getenv("CURSOR_LIVE_RUNS") != "1" {
		t.Log("read-only check complete; set CURSOR_LIVE_RUNS=1 to submit one potentially billable Run")
		return
	}
	var runID string
	for i, probe := range []struct{ path, body string }{
		{"/v1/responses", `{"model":"cursor-default","stream":true,"input":"Reply with just OK. Do not use tools or modify files."}`},
		{"/v1/chat/completions", `{"model":"cursor-default","messages":[{"role":"user","content":"Reply with just OK. Do not use tools or modify files."}]}`},
	} {
		up.replay = i != 0
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, probe.path, strings.NewReader(probe.body))
		c.Request.Header.Set("Content-Type", "application/json")
		var result *OpenAIForwardResult
		if probe.path == "/v1/chat/completions" {
			result, err = gateway.ForwardAsChatCompletions(c.Request.Context(), c, account, []byte(probe.body), "", "")
		} else {
			result, err = gateway.Forward(c.Request.Context(), c, account, []byte(probe.body))
		}
		if err != nil {
			t.Fatalf("%s: %v (downstream HTTP %d, create attempts: %d)", probe.path, err, w.Code, up.starts)
		}
		if result == nil || result.RequestID == "" || result.ResponseID == "" || up.starts != 1 || w.Code != http.StatusOK {
			t.Fatalf("%s: missing Run/response ID, wrong HTTP status, or unexpected create count", probe.path)
		}
		if runID != "" && runID != result.RequestID {
			t.Fatal("the two representations must correspond to the same live Run")
		}
		runID = result.RequestID
		out := w.Body.Bytes()
		if strings.Contains(string(out), key) {
			t.Fatal("upstream credential appeared in downstream output")
		}
		var usage gjson.Result
		var answer string
		if probe.path == "/v1/chat/completions" {
			j := gjson.ParseBytes(out)
			if !json.Valid(out) || !strings.HasPrefix(w.Header().Get("Content-Type"), "application/json") || j.Get("object").String() != "chat.completion" || j.Get("id").String() != result.ResponseID || j.Get("model").String() != cursorcloud.DefaultModel || j.Get("choices.0.message.role").String() != "assistant" || strings.TrimSpace(j.Get("choices.0.message.content").String()) == "" || j.Get("choices.0.finish_reason").String() != "stop" {
				t.Fatal("invalid Chat Completions JSON or empty assistant answer")
			}
			usage = j.Get("usage.total_tokens")
			answer = j.Get("choices.0.message.content").String()
		} else {
			completed := 0
			var started, delta bool
			for _, line := range strings.Split(w.Body.String(), "\n") {
				payload, data := strings.CutPrefix(line, "data: ")
				if !data {
					continue
				}
				j := gjson.Parse(payload)
				switch j.Get("type").String() {
				case "response.created":
					started = j.Get("response.id").String() == result.ResponseID
				case "response.output_text.delta":
					delta = delta || strings.TrimSpace(j.Get("delta").String()) != ""
				case "response.completed":
					completed++
					if j.Get("response.id").String() != result.ResponseID || j.Get("response.model").String() != cursorcloud.DefaultModel || j.Get("response.status").String() != "completed" || strings.TrimSpace(j.Get("response.output.0.content.0.text").String()) == "" {
						t.Fatal("invalid final Responses object")
					}
					usage = j.Get("response.usage.total_tokens")
					answer = j.Get("response.output.0.content.0.text").String()
				case "error", "response.failed":
					t.Fatal("received an error in Responses SSE")
				}
			}
			if !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") || !started || !delta || completed != 1 {
				t.Fatal("missing expected Responses SSE events")
			}
		}
		if usage.Type != gjson.Number || usage.Int() != int64(result.Usage.InputTokens+result.Usage.OutputTokens) {
			t.Fatalf("%s: OpenAI usage does not match metered Run", probe.path)
		}
		t.Logf("%s: HTTP %d, final text equals OK=%t, input=%d output=%d total=%d", probe.path, w.Code, strings.TrimSpace(answer) == "OK", result.Usage.InputTokens, result.Usage.OutputTokens, usage.Int())
	}
}
