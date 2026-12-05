// This test runs separately so installing V6 cannot change the active bank
// seen by the other admin handler tests.
package modeltraceintegration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/handler/admin"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type settingsRepo struct {
	service.SettingRepository
	writes int
}

func (r *settingsRepo) Set(context.Context, string, string) error {
	r.writes++
	return nil
}

type fixtureTransport func(*http.Request) (*http.Response, error)

func (f fixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestFingerprintRefreshAction(t *testing.T) {
	const commit = "09a0ae5009d943aa6cb5dd3c914b83b7e70826ac"
	path := os.Getenv("MODELTRACE_V6_REFERENCE_BANK")
	if path == "" {
		t.Skip("set MODELTRACE_V6_REFERENCE_BANK to exercise the admin action with the upstream bank")
	}
	bank, err := os.ReadFile(path)
	require.NoError(t, err)
	var offline bool
	var downloads int
	original := http.DefaultClient
	t.Cleanup(func() { http.DefaultClient = original })
	http.DefaultClient = &http.Client{Transport: fixtureTransport(func(r *http.Request) (*http.Response, error) {
		if offline {
			return nil, errors.New("fixture source offline")
		}
		var body []byte
		switch r.URL.String() {
		case "https://api.github.com/repos/xqy2006/ModelTrace/git/ref/heads/main":
			body = []byte(`{"ref":"refs/heads/main","object":{"type":"commit","sha":"` + commit + `"}}`)
		case "https://raw.githubusercontent.com/xqy2006/ModelTrace/" + commit + "/data/unified_bank.json":
			downloads++
			body = bank
		default:
			t.Fatalf("unexpected outbound request: %s", r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body))}, nil
	})}
	repo := &settingsRepo{}
	handler := &admin.AccountHandler{}
	handler.SetCodexTicketSettings(service.NewSettingService(repo, nil))
	const route = "/api/v1/admin/accounts/codex-ticket-fingerprint"
	router := gin.New()
	router.GET(route, handler.GetCodexFingerprintVersion)
	router.POST(route+"/refresh", handler.RefreshCodexFingerprint)
	call := func(method, path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		return w
	}
	for range 2 {
		res := call(http.MethodPost, route+"/refresh")
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var reply struct {
			Data struct {
				Commit string   `json:"commit"`
				Models []string `json:"models"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &reply))
		require.Equal(t, commit, reply.Data.Commit)
		require.Contains(t, reply.Data.Models, "gpt-6.2-sol")
	}
	require.Equal(t, 1, downloads)
	require.Equal(t, 1, repo.writes)
	offline = true
	res := call(http.MethodPost, route+"/refresh")
	require.Equal(t, http.StatusServiceUnavailable, res.Code)
	require.Contains(t, res.Body.String(), "CODEX_FINGERPRINT_SOURCE_UNAVAILABLE")
	res = call(http.MethodGet, route)
	require.Equal(t, http.StatusOK, res.Code)
	require.Contains(t, res.Body.String(), commit)
}
