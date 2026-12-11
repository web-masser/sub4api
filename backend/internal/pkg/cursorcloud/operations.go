package cursorcloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
)

// Native operations are for an operator using their own Cursor API key. No gateway route
// exposes this interface. Keep the list explicit: a new upstream endpoint is not implicitly enabled.
type Operation struct {
	Methods string
	Path    string
}

var operations = []Operation{
	{"GET POST", "/v1/agents"}, {"GET DELETE", "/v1/agents/:agent"},
	{"POST", "/v1/agents/:agent/archive"}, {"POST", "/v1/agents/:agent/unarchive"},
	{"GET", "/v1/agents/:agent/stream"}, {"GET", "/v1/agents/:agent/usage"},
	{"GET POST", "/v1/agents/:agent/runs"}, {"GET", "/v1/agents/:agent/runs/:run"},
	{"GET", "/v1/agents/:agent/runs/:run/stream"}, {"POST", "/v1/agents/:agent/runs/:run/cancel"},
	{"GET", "/v1/agents/:agent/artifacts"}, {"GET", "/v1/agents/:agent/artifacts/download"},
	{"GET POST", "/v1/projects"}, {"GET PATCH", "/v1/projects/:project"},
	{"GET", "/v1/projects/:project/agents"}, {"POST", "/v1/projects/:project/archive"},
	{"POST", "/v1/projects/:project/unarchive"}, {"POST", "/v1/projects/:project/join"},
	{"GET PATCH", "/v1/projects/:project/access"}, {"GET POST", "/v1/projects/:project/invites"},
	{"DELETE", "/v1/projects/:project/invites/:user"}, {"GET POST", "/v1/projects/:project/chats"},
	{"GET", "/v1/projects/:project/chats/:chat"}, {"GET", "/v1/projects/:project/chats/:chat/agents"},
	{"GET POST", "/v1/environments"}, {"GET PATCH DELETE", "/v1/environments/:env"},
	{"GET", "/v1/environments/:env/history"}, {"GET POST", "/v1/environments/:env/builds"},
	{"GET", "/v1/environments/:env/builds/active"}, {"GET", "/v1/environments/:env/builds/:build"},
	{"GET", "/v1/environments/:env/builds/:build/logs"},
	{"GET", "/v1/secrets"}, {"GET", "/v1/environments/:env/secrets"}, {"PUT DELETE", "/v1/environments/:env/secrets/:name"},
	{"GET", "/v1/team/secrets"}, {"PUT DELETE", "/v1/team/secrets/:name"}, {"PUT DELETE", "/v1/me/secrets/:name"},
	{"GET", "/v1/automations"}, {"GET PATCH", "/v1/automations/:automation"},
	{"POST", "/v1/sub-tokens"}, {"GET", "/v0/private-workers"}, {"GET", "/v0/private-workers/summary"},
	{"GET", "/v0/private-workers/:worker"}, {"GET POST DELETE", "/v0/private-workers/pools"},
	{"GET", "/v0/private-workers/pending-requests"}, {"GET", "/v0/private-workers/pending-requests/stream"},
	{"POST", "/v0/private-workers/claim"}, {"POST", "/v0/private-workers/tokens"},
	{"POST", "/v0/private-workers/claims/:request/release"}, {"POST", "/v0/private-workers/claims/:request/fail"},
	{"GET", "/v1/me"}, {"GET", "/v1/models"}, {"GET", "/v1/repositories"},
}

// Operations returns a copy so displaying or sorting the CLI list cannot change
// the method/path allowlist used to authorize a native request.
func Operations() []Operation { return append([]Operation(nil), operations...) }

func allowedOperation(method, path string) bool {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodPut, http.MethodDelete:
	default:
		return false
	}
	parts := strings.Split(path, "/")
	for _, op := range operations {
		pattern := strings.Split(op.Path, "/")
		if len(parts) != len(pattern) || !strings.Contains(" "+op.Methods+" ", " "+method+" ") {
			continue
		}
		match := true
		for i, v := range pattern {
			if strings.HasPrefix(v, ":") {
				match = validID(parts[i])
			} else {
				match = v == parts[i]
			}
			if !match {
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// Native sends one documented operator request. The caller owns the response body (including
// an SSE stream). Never resolve caller-supplied absolute URLs or follow artifact download links.
func (c *Client) Native(ctx context.Context, method, target string, body []byte, lastID string) (*http.Response, error) {
	u, err := url.ParseRequestURI(target)
	if err != nil || u.Host != "" || u.Scheme != "" || u.RawPath != "" || strings.ContainsAny(target, "#\r\n\\") || !allowedOperation(method, u.Path) {
		return nil, errors.New("unknown Cursor operation; use -list for documented methods and paths")
	}
	accept := "application/json"
	if strings.HasSuffix(u.Path, "/stream") {
		accept = "text/event-stream"
	}
	if lastID != "" && (accept != "text/event-stream" || len(lastID) > 1024 || strings.ContainsAny(lastID, "\r\n\x00")) {
		return nil, errors.New("invalid Last-Event-ID")
	}
	if len(body) == 0 {
		return c.request(ctx, method, target, nil, accept, lastID)
	}
	if method == http.MethodGet || !json.Valid(body) {
		return nil, errors.New("expected a valid JSON body for a write operation")
	}
	return c.request(ctx, method, target, bytes.NewReader(body), accept, lastID)
}
