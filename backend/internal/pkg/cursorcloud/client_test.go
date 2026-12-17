package cursorcloud

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func mockResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestRunDisconnectResumesThenPollsSameRun(t *testing.T) {
	var steps []string
	c, err := NewClient(func(req *http.Request) (*http.Response, error) {
		if user, password, ok := req.BasicAuth(); !ok || user != "secret" || password != "" || req.URL.Host != "api.cursor.com" {
			t.Fatal("incorrect upstream credentials or host")
		}
		steps = append(steps, req.Method+" "+req.URL.RequestURI())
		switch len(steps) {
		case 1:
			return mockResponse(201, `{"agent":{"id":"a"},"run":{"id":"r","agentId":"a","status":"CREATING"}}`), nil
		case 2:
			return mockResponse(200, "id: opaque\nevent: assistant\ndata: {\"text\":\"work in progress\"}\n\nid: ignored-partial\nevent: assistant\ndata: {"), nil
		case 3:
			if req.Header.Get("Last-Event-ID") != "opaque" {
				t.Fatal("expected last complete event ID")
			}
			return mockResponse(410, "do not expose this"), nil
		case 4:
			return mockResponse(200, `{"id":"r","agentId":"a","status":"FINISHED","result":"final only"}`), nil
		case 5:
			return mockResponse(200, `{"totalUsage":{"inputTokens":999,"outputTokens":999,"cacheReadTokens":999,"cacheWriteTokens":999,"totalTokens":3996},"runs":[{"id":"r","usage":{"inputTokens":3,"outputTokens":2,"cacheReadTokens":4,"cacheWriteTokens":1,"totalTokens":10}}]}`), nil
		default:
			t.Fatalf("unexpected request %v", steps)
			return nil, nil
		}
	}, "secret")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithTimeout(context.Background(), 2*time.Second)
	defer stop()
	r, err := c.Start(ctx, CreateAgentRequest{Prompt: Prompt{Text: "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	r, err = c.Wait(ctx, r, nil)
	if err != nil || r.Result == nil || *r.Result != "final only" {
		t.Fatalf("run %#v: %v", r, err)
	}
	u, err := c.RunUsage(ctx, r)
	if err != nil || u == nil || u.TotalTokens != 10 {
		t.Fatalf("usage %#v: %v", u, err)
	}
	want := "POST /v1/agents;GET /v1/agents/a/runs/r/stream;GET /v1/agents/a/runs/r/stream;GET /v1/agents/a/runs/r;GET /v1/agents/a/usage?runId=r"
	if strings.Join(steps, ";") != want {
		t.Fatalf("requests: %v", steps)
	}
}

func TestLostCreateResponseDoesNotSupplyAnIdentity(t *testing.T) {
	calls := 0
	client, _ := NewClient(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.URL.Path != AgentsPath {
			t.Fatalf("unexpected call while creating a run: %s %s", req.Method, req.URL.Path)
		}
		calls++
		return mockResponse(http.StatusCreated, `{"agent":{"id":"a"},"run":`), nil
	}, "k")
	r, err := client.Start(context.Background(), CreateAgentRequest{Prompt: Prompt{Text: "hello"}})
	if err == nil || r.ID != "" || r.AgentID != "" || calls != 1 {
		t.Fatalf("ambiguous creation: run=%#v, calls=%d, err=%v", r, calls, err)
	}
}

func TestCursorCreateWithMissingHTTPResponseDoesNotReplay(t *testing.T) {
	calls := 0
	client, _ := NewClient(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, nil
	}, "k")
	r, err := client.Start(context.Background(), CreateAgentRequest{Prompt: Prompt{Text: "hi"}})
	if err == nil || r.ID != "" || calls != 1 {
		t.Fatalf("missing response should be an ambiguous failure, not another POST: %#v, %d, %v", r, calls, err)
	}
}

func TestCursorCreateRejectsMismatchedAgentAndRun(t *testing.T) {
	c, _ := NewClient(func(*http.Request) (*http.Response, error) {
		return mockResponse(201, `{"agent":{"id":"expected"},"run":{"id":"r","agentId":"different","status":"RUNNING"}}`), nil
	}, "k")
	r, err := c.Start(context.Background(), CreateAgentRequest{Prompt: Prompt{Text: "hi"}})
	if err == nil || r.ID != "" || r.AgentID != "" {
		t.Fatalf("must not observe, cancel or bill a run with a mismatched agent: %#v, %v", r, err)
	}
}

func TestCursorKeyFormatValidationIsLocal(t *testing.T) {
	noNetwork := func(*http.Request) (*http.Response, error) {
		t.Fatal("key validation must not contact Cursor")
		return nil, nil
	}
	for _, key := range []string{"", " ", "user:password", "key\nsecond", "key\rsecond", "key\r\n"} {
		if _, err := NewClient(noNetwork, key); err == nil {
			t.Errorf("accepted invalid Basic Auth username %q", key)
		}
	}
	if _, err := NewClient(noNetwork, "test-cursor-key"); err != nil {
		t.Fatalf("valid API key shape was rejected: %v", err)
	}
}

func TestRunDoneWithoutResultAndTerminalFailures(t *testing.T) {
	for _, status := range []string{"ERROR", "CANCELLED", "EXPIRED"} {
		t.Run(status, func(t *testing.T) {
			c, _ := NewClient(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/stream") {
					return mockResponse(200, "event: done\ndata: {}\n\n"), nil
				}
				return mockResponse(200, `{"id":"r","agentId":"a","status":"`+status+`"}`), nil
			}, "k")
			r, err := c.Wait(context.Background(), Run{ID: "r", AgentID: "a"}, nil)
			if err != nil || r.Status != status {
				t.Fatalf("%v %v", r, err)
			}
		})
	}
}

func TestStreamBoundsAndIdentity(t *testing.T) {
	if readEvents(strings.NewReader(strings.Repeat("data: 123456789\n", maxEventBytes/10)), func(event) error { return nil }) == io.EOF {
		t.Fatal("unbounded event")
	}
	c, _ := NewClient(func(*http.Request) (*http.Response, error) {
		return mockResponse(200, "event: result\ndata: {\"runId\":\"another\",\"status\":\"FINISHED\",\"text\":\"wrong reply\"}\n\n"), nil
	}, "k")
	if _, err := c.Wait(context.Background(), Run{ID: "r", AgentID: "a"}, nil); err == nil {
		t.Fatal("accepted another run")
	}
}

func TestFinishedRunWithoutTextDoesNotProduceACompletion(t *testing.T) {
	c, _ := NewClient(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v1/agents/a/runs/r" {
			t.Fatalf("expected to read the same terminal run, got %s", req.URL.Path)
		}
		return mockResponse(200, `{"id":"r","agentId":"a","status":"FINISHED","result":" "}`), nil
	}, "k")
	r, err := c.Wait(context.Background(), Run{AgentID: "a", ID: "r", Status: "FINISHED"}, nil)
	if err == nil || !r.Terminal() {
		t.Fatalf("expected terminal run with unreadable final text: %#v, %v", r, err)
	}
}

func TestWaitDoesNotReopenAPreviouslyTerminalRun(t *testing.T) {
	client, _ := NewClient(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet || req.URL.Path != "/v1/agents/a/runs/r" {
			t.Fatalf("unexpected request for a known terminal run: %s %s", req.Method, req.URL.Path)
		}
		return mockResponse(200, `{"id":"r","agentId":"a","status":"RUNNING"}`), nil
	}, "k")
	r, err := client.Wait(context.Background(), Run{AgentID: "a", ID: "r", Status: "FINISHED"}, nil)
	if err == nil || r.Status != "FINISHED" {
		t.Fatalf("stale poll must not trigger cancellation of a known terminal run: %#v, %v", r, err)
	}
	if err := client.Cancel(context.Background(), r); err != nil {
		t.Fatalf("already-terminal run should not need cancellation: %v", err)
	}
}

func TestRunUsageRequiresExactRunAndCompleteCounters(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{
			name: "explicit zero counters are valid",
			body: `{"runs":[{"id":"r","usage":{"inputTokens":0,"outputTokens":0,"cacheReadTokens":0,"cacheWriteTokens":0,"totalTokens":0}}]}`,
		},
		{
			name:    "missing counters are not zero usage",
			body:    `{"totalUsage":{},"runs":[{"id":"r","usage":{}}]}`,
			wantErr: true,
		},
		{
			name:    "cache buckets must be included in the total",
			body:    `{"runs":[{"id":"r","usage":{"inputTokens":1,"outputTokens":2,"cacheReadTokens":3,"cacheWriteTokens":4,"totalTokens":3}}]}`,
			wantErr: true,
		},
		{
			name:    "a negative bucket cannot offset another bucket",
			body:    `{"runs":[{"id":"r","usage":{"inputTokens":2,"outputTokens":0,"cacheReadTokens":-1,"cacheWriteTokens":0,"totalTokens":1}}]}`,
			wantErr: true,
		},
		{
			name:    "null counter is missing",
			body:    `{"runs":[{"id":"r","usage":{"inputTokens":0,"outputTokens":0,"cacheReadTokens":null,"cacheWriteTokens":0,"totalTokens":0}}]}`,
			wantErr: true,
		},
		{
			name:    "wrong run cannot be charged",
			body:    `{"runs":[{"id":"other","usage":{"inputTokens":1,"outputTokens":2,"cacheReadTokens":0,"cacheWriteTokens":0,"totalTokens":3}}]}`,
			wantErr: true,
		},
		{
			name:    "unfiltered response cannot stand in for an exact run lookup",
			body:    `{"runs":[{"id":"r","usage":{"inputTokens":1,"outputTokens":2,"cacheReadTokens":0,"cacheWriteTokens":0,"totalTokens":3}},{"id":"other"}]}`,
			wantErr: true,
		},
		{
			name:    "overflow cannot wrap buckets to zero",
			body:    `{"runs":[{"id":"r","usage":{"inputTokens":9223372036854775807,"outputTokens":9223372036854775807,"cacheReadTokens":2,"cacheWriteTokens":0,"totalTokens":0}}]}`,
			wantErr: true,
		},
		{
			name:    "aggregate without exact run is rejected",
			body:    `{"totalUsage":{"inputTokens":0,"outputTokens":0,"cacheReadTokens":0,"cacheWriteTokens":0,"totalTokens":0}}`,
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewClient(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.RequestURI() != "/v1/agents/a/usage?runId=r" {
					t.Fatalf("unexpected usage scope %s", req.URL.RequestURI())
				}
				return mockResponse(200, tc.body), nil
			}, "k")
			if err != nil {
				t.Fatal(err)
			}
			u, err := c.RunUsage(context.Background(), Run{AgentID: "a", ID: "r"})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %#v", u)
				}
				if u != nil {
					t.Fatal("rejected usage must not reach billing")
				}
				return
			}
			if err != nil || u == nil || u.TotalTokens != 0 {
				t.Fatalf("usage %#v, err %v", u, err)
			}
		})
	}
}

func TestInferenceInput(t *testing.T) {
	for _, body := range []string{`{"model":"cursor-default"}`, `{"model":"cursor-default","input":[]}`, `{"model":"cursor-default","input":" "}`} {
		if _, err := ParseInference([]byte(body), true, DefaultModel); err == nil {
			t.Fatalf("empty input should not be eligible to create a run: %s", body)
		}
	}
	for _, tc := range []struct{ public, mapped, want string }{
		{DefaultModel, "", ""},
		{DefaultModel, DefaultModel, ""},
		{DefaultModel, "composer-2", "composer-2"},
		{"my-default", DefaultModel, ""},
		{"composer-latest", "", "composer-latest"},
	} {
		w, err := ParseInference([]byte(`{"model":"`+tc.public+`","input":"hi"}`), true, tc.mapped)
		if err != nil {
			t.Fatal(err)
		}
		if tc.want == "" && w.Agent.Model != nil || tc.want != "" && (w.Agent.Model == nil || w.Agent.Model.ID != tc.want) {
			t.Errorf("%q mapped to %q: unexpected upstream model %#v", tc.public, tc.mapped, w.Agent.Model)
		}
	}
	w, err := ParseInference([]byte(`{"model":"alias","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"look"},{"type":"input_image","image_url":"data:image/png;base64,YQ=="}]}],"instructions":"system","stream":true,"store":false,"cursor":{"model_params":[{"id":"fast","value":"true"}]}}`), true, "upstream")
	if err != nil {
		t.Fatal(err)
	}
	if w.Agent.Prompt.Text != "SYSTEM:\nsystem\n\nUSER:\nlook\n[image 1]" || w.Agent.Prompt.Images[0].MIMEType != "image/png" || w.Agent.Model.ID != "upstream" || len(w.Agent.Model.Params) != 1 || !w.Stream {
		t.Fatalf("%#v", w)
	}
	if _, err := ParseInference([]byte(`{"model":"cursor-default","input":"hi","cursor":{"model_params":[{"id":"fast","value":"true"}]}}`), true, DefaultModel); err == nil {
		t.Fatal("model-specific parameters must not be sent to an unspecified upstream model")
	}
	if _, err := ParseInference([]byte(`{"model":"cursor-default","input":"hi","tools":[],"tool_choice": "none"}`), true, DefaultModel); err != nil {
		t.Fatalf("explicitly disabling client tools is a valid text request: %v", err)
	}
	if _, err := ParseInference([]byte(`{"model":"composer","input":"hi","cursor":{"model_params":[{"id":"fast","value":"true"},{"id":"fast","value":"false"}]}}`), true, "composer"); err == nil {
		t.Fatal("ambiguous duplicate model parameters must be rejected before starting a run")
	}
	if _, err := ParseInference([]byte(`{"model":"composer","input":"hi","cursor":{"model_params":[{"id":" fast ","value":"true"}]}}`), true, "composer"); err == nil {
		t.Fatal("model parameter IDs must match the upstream catalog exactly")
	}
	if _, err := ParseInference([]byte(`{"model":"alias","input": [
		{"type":"message","role":"user","content":"whitespace is valid"}
	]}`), true, ""); err != nil {
		t.Fatalf("accepted Responses input with surrounding whitespace: %v", err)
	}
	for _, tc := range []struct {
		body      string
		responses bool
	}{
		{`{"model":"m","messages":[{"role":"user","content":"hello"}],"max_tokens":10,"max_completion_tokens":20,"temperature":0.2,"top_p":1,"presence_penalty":0,"frequency_penalty":0,"stop":["END"],"seed":1,"response_format":{"type":"text"},"reasoning_effort":"medium","verbosity":"low","service_tier":"auto","parallel_tool_calls":false,"logit_bias":{"42":0},"logprobs":false,"top_logprobs":0,"prediction":{"type":"content","content":""},"modalities":["text"],"web_search_options":{},"prompt_cache_key":"k","safety_identifier":"s","store":false}`, false},
		{`{"model":"m","input":"hello","max_output_tokens":256,"max_tool_calls":1,"truncation":"auto","include":[],"reasoning":{"effort":"low"},"text":{"format":{"type":"text"}},"instructions":"system","temperature":0.2,"top_p":1,"store":false}`, true},
	} {
		w, err := ParseInference([]byte(tc.body), tc.responses, "")
		if err != nil {
			t.Fatalf("standard OpenAI fields should be accepted: %v\n%s", err, tc.body)
		}
		raw, _ := json.Marshal(w.Agent)
		if strings.Contains(string(raw), "max_") || strings.Contains(string(raw), "temperature") || strings.Contains(string(raw), "repos") {
			t.Fatalf("OpenAI sampling fields must not be forwarded to Cursor: %s", raw)
		}
		if !strings.Contains(w.Agent.Prompt.Text, "hello") {
			t.Fatalf("prompt lost while ignoring OpenAI fields: %#v", w.Agent)
		}
	}
	if _, err := ParseInference([]byte(`{"model":"m","messages":[{"role":"user","content":"hello"}],"input":"x"}`), false, ""); err == nil {
		t.Fatal("messages and input must not be combined")
	}
	for _, extra := range []string{
		`,"cursor":{"agent_id":"other"}`, `,"cursor":{"env_vars":{"KEY":"value"}}`,
		`,"agentId":"other"`, `,"repos":[]`, `,"env":{"type":"pool"}`, `,"mcpServers":[]`,
		`,"previous_response_id":"r"`, `,"store":true`, `,"tools":[{"type":"function"}]`, `,"n":2`,
	} {
		if _, err := ParseInference([]byte(`{"model":"m","messages":[{"role":"user","content":"hello"}]`+extra+`}`), false, ""); err == nil {
			t.Fatalf("accepted %s", extra)
		}
	}
	for _, raw := range []string{"file:///secret", "/relative/image", "data:text/plain;base64,YQ==", "data:image/gif;base64,%", "https://u:p@host/image"} {
		if _, err := imageFromURL(raw); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	if img, err := imageFromURL("https://images.example/image.png"); err != nil || img.URL != "https://images.example/image.png" || img.Data != "" {
		t.Fatalf("HTTP image should be passed to Cursor as a URL: %#v, %v", img, err)
	}
}

func TestNativeOperationsAreRestricted(t *testing.T) {
	list := Operations()
	for i := range list {
		if list[i].Path == AgentsPath {
			list[i].Methods = "DELETE"
		}
	}
	if allowedOperation(http.MethodDelete, AgentsPath) {
		t.Fatal("editing a listed operation must not broaden the native client allowlist")
	}
	calls := 0
	c, _ := NewClient(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != http.MethodGet || req.Header.Get("Accept") != "text/event-stream" || req.Header.Get("Last-Event-ID") != "opaque" {
			t.Fatal("missing SSE headers")
		}
		return mockResponse(200, ""), nil
	}, "k")
	for _, target := range []string{"https://other/v1/me", "//other/v1/me", "/v1/projects/../me", "/v1/agents/%2e%2e", "/v1/not-listed", "/v1/agents/a%2Fr"} {
		if _, err := c.Native(context.Background(), "GET", target, nil, ""); err == nil {
			t.Fatalf("accepted %s", target)
		}
	}
	if _, err := c.Native(context.Background(), http.MethodDelete, "/v1/models", nil, ""); err == nil {
		t.Fatal("accepted an undocumented method on the model catalog")
	}
	if _, err := c.Native(context.Background(), http.MethodGet, "/v1/models", nil, "opaque"); err == nil {
		t.Fatal("a stream resume cursor must not be sent to a JSON endpoint")
	}
	if _, err := c.Native(context.Background(), http.MethodPost, "/v1/projects", []byte(`{"name":`), ""); err == nil {
		t.Fatal("a malformed JSON body must not reach a native write endpoint")
	}
	resp, err := c.Native(context.Background(), http.MethodGet, "/v1/agents/a/stream", nil, "opaque")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if calls != 1 {
		t.Fatalf("%d network requests", calls)
	}
}

func TestModelsRejectsMalformedCatalogWithoutReturningPartialIDs(t *testing.T) {
	client, _ := NewClient(func(*http.Request) (*http.Response, error) {
		return mockResponse(200, `{"items":[{"id":"valid-first"},{"id":false}]}`), nil
	}, "k")
	models, err := client.Models(context.Background())
	if err == nil || len(models.Items) != 0 {
		t.Fatalf("partially decoded catalog: %#v, %v", models, err)
	}
}

func TestNativeOperatorRequestsPreserveMethodQueryAndJSON(t *testing.T) {
	for _, tc := range []struct{ method, target, body string }{
		{"PATCH", "/v1/projects/proj-1", `{"name":"renamed"}`},
		{"GET", "/v1/environments/env-1/builds/build-1/logs?cursor=last-page", ""},
		{"PUT", "/v1/environments/env-1/secrets/BUILD_VAR", `{"value":"example"}`},
		{"GET", "/v1/automations/auto-1", ""},
		{"DELETE", "/v1/projects/proj-1/invites/user-1", ""},
		{"GET", "/v0/private-workers/pending-requests?limit=1", ""},
	} {
		t.Run(tc.method+" "+tc.target, func(t *testing.T) {
			c, _ := NewClient(func(req *http.Request) (*http.Response, error) {
				if req.Method != tc.method || req.URL.RequestURI() != tc.target || req.URL.Scheme != "https" || req.URL.Host != "api.cursor.com" {
					t.Fatalf("unexpected request: %s %s", req.Method, req.URL)
				}
				if key, password, ok := req.BasicAuth(); !ok || key != "operator-key" || password != "" {
					t.Fatal("native requests must authenticate only with the operator's Cursor API key")
				}
				if tc.body != "" {
					body, err := io.ReadAll(req.Body)
					if err != nil || string(body) != tc.body || req.Header.Get("Content-Type") != "application/json" {
						t.Fatal("native JSON request body was not preserved")
					}
				}
				return mockResponse(200, "{}"), nil
			}, "operator-key")
			resp, err := c.Native(context.Background(), tc.method, tc.target, []byte(tc.body), "")
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
		})
	}
}

func TestNewAPIChannelHiPayloadsBecomeTheSameCursorCreate(t *testing.T) {
	chat := []byte(`{"model":"grok-4.6","stream":false,"messages":[{"role":"user","content":"hi"}],"max_tokens":16}`)
	responses := []byte(`{"model":"grok-4.6","input":[{"role":"user","content":"hi"}],"stream":false}`)
	a, err := ParseInference(chat, false, "grok-4.6")
	if err != nil {
		t.Fatal(err)
	}
	b, err := ParseInference(responses, true, "grok-4.6")
	if err != nil {
		t.Fatal(err)
	}
	rawA, err := json.Marshal(a.Agent)
	if err != nil {
		t.Fatal(err)
	}
	rawB, err := json.Marshal(b.Agent)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"prompt":{"text":"USER:\nhi"},"model":{"id":"grok-4.6"}}`
	if string(rawA) != want || string(rawB) != want {
		t.Fatalf("chat=%s responses=%s", rawA, rawB)
	}
}

func TestCursorQuotaFeedbackFromRunStream(t *testing.T) {
	for _, tc := range []struct {
		event, body string
		disabled    bool
	}{
		{"error", `{"code":"insufficient_quota","message":"private"}`, true},
		{"response.failed", `{"response":{"status":"failed","error":{"code":"upstream_error","message":"Increase limits for faster responses You're out of usage. Switch to Auto or Composer 2.5, or ask your admin to increase your limit to continue."}}}`, true},
		{"assistant", `{"code":"insufficient_quota","message":"You're out of usage."}`, false},
	} {
		data := "event: " + tc.event + "\ndata: " + tc.body + "\n\n" +
			"event: result\ndata: {\"runId\":\"r\",\"status\":\"FINISHED\",\"text\":\"ok\"}\n\n"
		c, _ := NewClient(func(*http.Request) (*http.Response, error) { return mockResponse(200, data), nil }, "key")
		observed := false
		c.OnHTTPError = func(e *HTTPError) { observed = e.Exhausted() }
		_, err := c.Wait(context.Background(), Run{ID: "r", AgentID: "a", Status: "RUNNING"}, nil)
		if observed != tc.disabled || (err != nil) != tc.disabled || (err != nil && strings.Contains(err.Error(), "private")) {
			t.Fatalf("event %s: observed=%t err=%v", tc.event, observed, err)
		}
	}
}

func TestCursorProviderQuotaFeedback(t *testing.T) {
	for _, tc := range []struct {
		code, message       string
		exhausted, rateOnly bool
	}{
		{"insufficient_quota", "", true, false},
		{"quota_exhausted", "", true, false},
		{"rate_limit_exceeded", "", false, true},
		{"resource_exhausted", "try again later", false, true},
		{"", "unknown 429", false, true},
		{"usage_limit_exceeded", "out of credits", true, false},
		{"usage_limit_exceeded", "enable on-demand billing", false, false},
		{"usage_limit_exceeded", "temporary limit reached", false, true},
		{"", "Increase limits for faster responses\nYou’re out of usage. Switch to Auto.", true, false},
		{"upstream_error", "You are out of usage.", true, false},
		{"upstream_error", "Increase limits for faster responses", false, true},
		{"resource_exhausted", "You’re out of usage data for this request", false, true},
		{"", "If you're out of usage, ask your admin", false, true},
		{"usage_limit_exceeded", "On-demand billing must be enabled", false, false},
	} {
		e := ProviderError(429, tc.code, tc.message)
		if e.Exhausted() != tc.exhausted || e.RateLimited() != tc.rateOnly {
			t.Errorf("incorrect classification for %q (%q): exhausted=%t, limited=%t", tc.code, tc.message, e.Exhausted(), e.RateLimited())
		}
	}
}

func TestUsageLimitErrorCodeIsExposedWithoutTheResponseBody(t *testing.T) {
	secret := "https://www.cursor.com/dashboard?tab=settings&token=secret-value"
	body := `{"error":{"code":"usage_limit_exceeded","message":"On-demand usage is required. Enable on-demand usage for your team at ` + secret + `"}}`
	c, err := NewClient(func(*http.Request) (*http.Response, error) {
		return mockResponse(400, body), nil
	}, "k")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Start(context.Background(), CreateAgentRequest{Prompt: Prompt{Text: "hi"}})
	var he *HTTPError
	if !errors.As(err, &he) || he.Status != 400 || he.Code != "usage_limit_exceeded" {
		t.Fatalf("%#v %v", he, err)
	}
	if strings.Contains(err.Error(), "dashboard") || strings.Contains(err.Error(), "secret-value") || strings.Contains(err.Error(), "cursor.com") {
		t.Fatalf("upstream body leaked: %s", err.Error())
	}
	if !strings.Contains(err.Error(), "usage_limit_exceeded") {
		t.Fatal(err)
	}

	c, err = NewClient(func(*http.Request) (*http.Response, error) {
		return mockResponse(400, `{"error":{"code":"usage_limit_exceeded\nsecret-value","message":"leak"}}`), nil
	}, "k")
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Start(context.Background(), CreateAgentRequest{Prompt: Prompt{Text: "hi"}})
	if err == nil || strings.Contains(err.Error(), "secret-value") || strings.Contains(err.Error(), "leak") || strings.Contains(err.Error(), "usage_limit_exceeded") {
		t.Fatalf("unlisted code leaked: %v", err)
	}
}
