package cursorcloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	AgentsPath       = "/v1/agents"
	ModelsPath       = "/v1/models"
	DefaultModel     = "cursor-default" // public gateway alias, never sent as a Cursor model ID
	maxResponseBytes = 8 << 20
)

type Prompt struct {
	Text   string  `json:"text"`
	Images []Image `json:"images,omitempty"`
}
type Image struct {
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mimeType,omitempty"`
	URL      string `json:"url,omitempty"`
}
type ModelParam struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}
type ModelSelection struct {
	ID     string       `json:"id"`
	Params []ModelParam `json:"params,omitempty"`
}

// ClientTool is one OpenAI function the caller will execute.
type ClientTool struct {
	Name        string
	Description string
	Parameters  json.RawMessage
	Custom      bool
	Namespace   string
	BareName    string
	// Kind is local_shell, shell, or apply_patch for built-in Responses tools.
	Kind string
}

// ToolNamespace is the original Responses namespace of a flattened child tool.
type ToolNamespace struct {
	Namespace string
	Name      string
}

// ToolCall is one function call to return to the OpenAI client.
type ToolCall struct {
	ID        string
	Name      string
	Arguments string
}

// Do not accept existing agent IDs, repositories, environments or remote tools from inference callers.
type CreateAgentRequest struct {
	Prompt            Prompt                   `json:"prompt"`
	Model             *ModelSelection          `json:"model,omitempty"`
	Tools             []ClientTool             `json:"-"`
	ToolChoice        string                   `json:"-"`
	DisableLocalTools bool                     `json:"-"`
	CustomNames       map[string]bool          `json:"-"`
	FunctionNames     map[string]bool          `json:"-"`
	NamespaceTools    map[string]ToolNamespace `json:"-"`
	ToolKinds         map[string]string        `json:"-"`
	// Only terminal tool replies from the caller, never native agent IDs or
	// server-side instructions. These fields do not go to the cloud API.
	ToolOutputs     map[string]string `json:"-"`
	CallerKeyID     int64             `json:"-"`
	CallerAccountID int64             `json:"-"`
}
type Run struct {
	ID        string     `json:"id"`
	AgentID   string     `json:"agentId"`
	Status    string     `json:"status"`
	Result    *string    `json:"result"`
	ToolCalls []ToolCall `json:"-"`
	// Reasoning is the included-channel thinking trace. Cloud Agents leave it empty.
	Reasoning string `json:"-"`
}

// IncludedModel reports the Grok models that must run on the local included pool.
func IncludedModel(model string) bool {
	switch strings.ToLower(strings.TrimSpace(model)) {
	case "grok-4.7", "grok-4.6", "grok-4.5":
		return true
	default:
		return false
	}
}

// Usage is for one run. Cursor's uncached input, cache writes, cache reads and
// output are disjoint buckets; OpenAI prompt_tokens includes all three input buckets.
type Usage struct {
	InputTokens      int `json:"inputTokens"`
	OutputTokens     int `json:"outputTokens"`
	CacheWriteTokens int `json:"cacheWriteTokens"`
	CacheReadTokens  int `json:"cacheReadTokens"`
	TotalTokens      int `json:"totalTokens"`
	inputPresent     [5]bool
}

// UnmarshalJSON keeps the distinction between an explicitly reported zero and
// a missing usage counter. Cursor normally returns all five counters, but a
// partially populated usage object must not be silently treated as a complete
// zero-usage record.
func (u *Usage) UnmarshalJSON(data []byte) error {
	var v struct {
		InputTokens      *int `json:"inputTokens"`
		OutputTokens     *int `json:"outputTokens"`
		CacheWriteTokens *int `json:"cacheWriteTokens"`
		CacheReadTokens  *int `json:"cacheReadTokens"`
		TotalTokens      *int `json:"totalTokens"`
	}
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	*u = Usage{}
	if v.InputTokens != nil {
		u.InputTokens, u.inputPresent[0] = *v.InputTokens, true
	}
	if v.OutputTokens != nil {
		u.OutputTokens, u.inputPresent[1] = *v.OutputTokens, true
	}
	if v.CacheWriteTokens != nil {
		u.CacheWriteTokens, u.inputPresent[2] = *v.CacheWriteTokens, true
	}
	if v.CacheReadTokens != nil {
		u.CacheReadTokens, u.inputPresent[3] = *v.CacheReadTokens, true
	}
	if v.TotalTokens != nil {
		u.TotalTokens, u.inputPresent[4] = *v.TotalTokens, true
	}
	return nil
}

func (u *Usage) valid() bool {
	if u == nil || u.TotalTokens < 0 {
		return false
	}
	for _, present := range u.inputPresent {
		if !present {
			return false
		}
	}
	// Subtract from the declared total instead of summing untrusted integers.
	remaining := u.TotalTokens
	for _, count := range [...]int{u.InputTokens, u.OutputTokens, u.CacheWriteTokens, u.CacheReadTokens} {
		if count < 0 || count > remaining {
			return false
		}
		remaining -= count
	}
	return remaining == 0
}

// DoFunc lets the gateway keep its account-scoped connection pool and proxy. It must not follow redirects.
type DoFunc func(*http.Request) (*http.Response, error)
type Client struct {
	do  DoFunc
	key string
}

// ValidAPIKeyFormat checks only the Basic Auth username shape. CheckKey verifies it remotely.
func ValidAPIKeyFormat(key string) bool {
	return strings.TrimSpace(key) != "" && !strings.ContainsAny(key, ":\r\n")
}

func NewClient(do DoFunc, key string) (*Client, error) {
	if !ValidAPIKeyFormat(key) {
		return nil, errors.New("invalid Cursor API key")
	}
	if do == nil {
		return nil, errors.New("missing Cursor HTTP transport")
	}
	return &Client{do: do, key: strings.TrimSpace(key)}, nil
}

// HTTPError intentionally contains no upstream body, URL query, or credentials.
type HTTPError struct {
	Status int
	Code   string
}

func (e *HTTPError) Error() string {
	if e.Code == "usage_limit_exceeded" {
		return fmt.Sprintf("Cursor Cloud API returned HTTP %d (usage_limit_exceeded). On-demand usage must be enabled before a background agent can start.", e.Status)
	}
	if e.Code != "" {
		return fmt.Sprintf("Cursor Cloud API returned HTTP %d (%s)", e.Status, e.Code)
	}
	return fmt.Sprintf("Cursor Cloud API returned HTTP %d", e.Status)
}

// cursorPublicErrorCode keeps a short upstream code when it is on the fixed
// list. The rest of the response, including any message or URL, is discarded.
func cursorPublicErrorCode(body io.Reader) string {
	b, err := io.ReadAll(io.LimitReader(body, 4096))
	if err != nil || len(b) == 0 {
		return ""
	}
	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &payload) != nil {
		return ""
	}
	switch payload.Error.Code {
	case "usage_limit_exceeded", "rate_limit_exceeded", "insufficient_quota",
		"invalid_model", "model_not_found", "unauthorized", "invalid_api_key":
		return payload.Error.Code
	default:
		return ""
	}
}

func (c *Client) request(ctx context.Context, method, path string, body io.Reader, accept, lastID string) (*http.Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, BaseURL+path, body)
	if err != nil {
		return nil, errors.New("invalid Cursor API request")
	}
	req.SetBasicAuth(c.key, "")
	req.Header.Set("Accept", accept)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	resp, err := c.do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("Cursor Cloud API connection failed")
	}
	if resp == nil || resp.Body == nil {
		return nil, errors.New("invalid Cursor HTTP response")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		code := cursorPublicErrorCode(resp.Body)
		resp.Body.Close()
		return nil, &HTTPError{Status: resp.StatusCode, Code: code}
	}
	return resp, nil
}

func (c *Client) json(ctx context.Context, method, path string, body []byte, out any) error {
	var input io.Reader
	if body != nil {
		input = bytes.NewReader(body)
	}
	resp, err := c.request(ctx, method, path, input, "application/json", "")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("incomplete Cursor JSON response")
	}
	if len(b) > maxResponseBytes || json.Unmarshal(b, out) != nil {
		return errors.New("invalid or oversized Cursor JSON response")
	}
	return nil
}

func (c *Client) CheckKey(ctx context.Context) error {
	var me struct {
		Name string `json:"apiKeyName"`
	}
	if err := c.json(ctx, http.MethodGet, "/v1/me", nil, &me); err != nil {
		return err
	}
	if me.Name == "" {
		return errors.New("invalid Cursor key-info response")
	}
	return nil
}

func (c *Client) Models(ctx context.Context) (ModelList, error) {
	var list ModelList
	if err := c.json(ctx, http.MethodGet, ModelsPath, nil, &list); err != nil {
		return ModelList{}, err
	}
	return list, nil
}

func validID(id string) bool {
	if id == "" || len(id) > 256 {
		return false
	}
	for _, b := range []byte(id) {
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '-' || b == '_') {
			return false
		}
	}
	return true
}

// Start is the only inference operation that creates a run. A lost POST response is ambiguous: never replay it.
func (c *Client) Start(ctx context.Context, req CreateAgentRequest) (Run, error) {
	b, err := json.Marshal(req)
	if err != nil {
		return Run{}, err
	}
	var result struct {
		Agent struct {
			ID string `json:"id"`
		} `json:"agent"`
		Run Run `json:"run"`
	}
	if err := c.json(ctx, http.MethodPost, AgentsPath, b, &result); err != nil {
		return Run{}, err
	}
	r := result.Run
	if !validID(result.Agent.ID) || !validID(r.ID) || (r.AgentID != "" && r.AgentID != result.Agent.ID) {
		return Run{}, errors.New("invalid Cursor agent/run identity")
	}
	r.AgentID = result.Agent.ID
	return r, nil
}

func (r Run) path() string { return AgentsPath + "/" + r.AgentID + "/runs/" + r.ID }
func (c *Client) Cancel(ctx context.Context, r Run) error {
	if !validID(r.AgentID) || !validID(r.ID) {
		return errors.New("invalid Cursor run identity")
	}
	if r.Terminal() {
		return nil
	}
	return c.json(ctx, http.MethodPost, r.path()+"/cancel", nil, nil)
}

func (c *Client) RunUsage(ctx context.Context, r Run) (*Usage, error) {
	if !validID(r.AgentID) || !validID(r.ID) {
		return nil, errors.New("invalid Cursor run identity")
	}
	var out struct {
		Runs []struct {
			ID    string `json:"id"`
			Usage *Usage `json:"usage"`
		} `json:"runs"`
	}
	if err := c.json(ctx, http.MethodGet, AgentsPath+"/"+r.AgentID+"/usage?runId="+url.QueryEscape(r.ID), nil, &out); err != nil {
		return nil, err
	}
	// With runId, Cursor documents `runs[0].usage` as the per-run value.
	// totalUsage may include side chats and usage not tied to a run, so never
	// use it for gateway billing when the exact run entry is absent.
	if len(out.Runs) != 1 || out.Runs[0].ID != r.ID {
		return nil, errors.New("unexpected Cursor usage scope")
	}
	if !out.Runs[0].Usage.valid() {
		return nil, errors.New("invalid Cursor run usage")
	}
	return out.Runs[0].Usage, nil
}

func waitInterval(ctx context.Context, delay time.Duration) error {
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
