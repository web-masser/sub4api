package routes

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/handler"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestLegacyAccountCompatibilityRoutes(t *testing.T) {
	r := gin.New()
	group := r.Group("/admin")
	handlers := &handler.Handlers{Admin: &handler.AdminHandlers{}}
	registerAccountRoutes(group, handlers, func(c *gin.Context) { c.Next() })
	registerEmailManagementRoutes(group, handlers)
	registerProxyRoutes(group, handlers, func(c *gin.Context) { c.Next() })
	for _, tc := range []struct {
		method, path, reason string
		status               int
	}{
		{"PUT", "/admin/accounts/1/auto-reauth", "OAUTH_INTERACTION_REQUIRED", http.StatusConflict},
		{"POST", "/admin/accounts/1/reauthorize", "OAUTH_INTERACTION_REQUIRED", http.StatusConflict},
		{"POST", "/admin/emails/batch-reauthorize", "OAUTH_INTERACTION_REQUIRED", http.StatusConflict},
		{"GET", "/admin/accounts/1/codex-ticket-invalidations/5", "TICKET_HISTORY_READ_ONLY", http.StatusGone},
		{"POST", "/admin/accounts/1/codex-ticket-harvest", "TICKET_HISTORY_READ_ONLY", http.StatusGone},
		{"PUT", "/admin/accounts/1/codex-ticket-participation", "TICKET_HISTORY_READ_ONLY", http.StatusGone},
		{"PUT", "/admin/proxies/codex-ticket-pool", "TICKET_HISTORY_READ_ONLY", http.StatusGone},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			r.ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
			require.Equal(t, tc.status, w.Code)
			require.Contains(t, w.Body.String(), tc.reason)
			require.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		})
	}
}
