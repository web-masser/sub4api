package reauthorize

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecodeSessionCookieValue(t *testing.T) {
	payload := map[string]any{
		"workspaces": []any{map[string]any{"id": "ws-1", "kind": "personal"}},
	}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	token := base64.RawURLEncoding.EncodeToString(raw) + ".sig.tail"

	got, ok := decodeSessionCookieValue(token)
	require.True(t, ok)
	workspaces, _ := got["workspaces"].([]any)
	require.Len(t, workspaces, 1)
}

func TestConsentChallengeHref(t *testing.T) {
	html := `<a href="https://auth.openai.com/api/accounts/consent?consent_challenge=abc&amp;next=1">Found</a>`
	href := consentChallengeHref([]byte(html))
	assert.Contains(t, href, "consent_challenge=abc")
	assert.Contains(t, href, "next=1")
	assert.NotContains(t, href, "&amp;")
}

func TestSubmitWorkspaceSelectFollowsContinueURL(t *testing.T) {
	var hits []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/accounts/workspace/select", func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.Method+" "+r.URL.Path)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		assert.Equal(t, "ws-1", body["workspace_id"])
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"continue_url": "/api/oauth/oauth2/auth?client_id=app",
			"page": map[string]any{
				"type": "external_url",
				"payload": map[string]any{
					"url": "/api/oauth/oauth2/auth?client_id=app",
				},
			},
		})
	})
	mux.HandleFunc("/api/oauth/oauth2/auth", func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.Method+" "+r.URL.Path)
		http.Redirect(w, r, "/api/accounts/consent?consent_challenge=ch", http.StatusFound)
	})
	mux.HandleFunc("/api/accounts/consent", func(w http.ResponseWriter, r *http.Request) {
		hits = append(hits, r.Method+" "+r.URL.RequestURI())
		if r.Method != http.MethodGet {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Query().Get("consent_challenge") == "" {
			http.Error(w, "missing", http.StatusBadRequest)
			return
		}
		http.Redirect(w, r, "http://localhost:1455/auth/callback?code=ac_test.code&state=s", http.StatusFound)
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := &OAuthClient{
		Issuer: srv.URL,
		UA:     "test",
		logf:   func(string, ...any) {},
		authSession: map[string]any{
			"workspaces": []any{map[string]any{"id": "ws-1"}},
		},
	}
	client.followClient = srv.Client()
	client.noFollowClient = &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	code := client.submitWorkspaceAndOrg(t.Context(), srv.URL+"/sign-in-with-chatgpt/codex/consent")
	assert.Equal(t, "ac_test.code", code)
	joined := strings.Join(hits, " | ")
	assert.Contains(t, joined, "POST /api/accounts/workspace/select")
	assert.Contains(t, joined, "GET /api/oauth/oauth2/auth")
	assert.Contains(t, joined, "consent_challenge=ch")
	assert.NotContains(t, joined, "POST /api/accounts/consent")
}

func TestRememberAuthSessionFromMFAVerify(t *testing.T) {
	client := &OAuthClient{logf: func(string, ...any) {}}
	raw := []byte(`{"continue_url":"/sign-in-with-chatgpt/codex/consent","page":{"type":"sign_in_with_chatgpt_codex_consent"},"oai-client-auth-session":{"workspaces":[{"id":"ws-2fa"}]}}`)
	client.rememberAuthSession(raw)
	workspaces, _ := client.authSession["workspaces"].([]any)
	require.Len(t, workspaces, 1)
	ws, _ := workspaces[0].(map[string]any)
	assert.Equal(t, "ws-2fa", ws["id"])
}

func TestLocationFromHTMLCallback(t *testing.T) {
	body := `<a href="http://localhost:1455/auth/callback?code=ac_from_html&amp;state=s">Found</a>`
	loc := locationFromHTML([]byte(body))
	parsed, err := url.Parse(loc)
	require.NoError(t, err)
	assert.Equal(t, "ac_from_html", parsed.Query().Get("code"))
}
