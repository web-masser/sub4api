package admin

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/pkg/openai"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func openAIOAuthAccount(id int64) *service.Account {
	return &service.Account{ID: id, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive}
}

func TestOpenAIRefreshInteractionClassification(t *testing.T) {
	require.True(t, needsInteractiveOpenAIRefresh(openai.NewRefreshTokenError(400, []byte(`{"error":"invalid_grant"}`))))
	require.False(t, needsInteractiveOpenAIRefresh(openai.NewRefreshTokenError(503, nil)))
	require.False(t, needsInteractiveOpenAIRefresh(openai.NewRefreshTokenError(401, []byte(`{"error":"invalid_client"}`))))
	require.False(t, needsInteractiveOpenAIRefresh(errors.New("connection reset")))
	_, _, err := (&AccountHandler{}).refreshSingleAccount(t.Context(), openAIOAuthAccount(1))
	require.ErrorIs(t, err, oauthInteractionRequired())
}

func TestLegacyAutoReauthRequiresInteractiveOAuth(t *testing.T) {
	router := gin.New()
	router.PUT("/accounts/:id/auto-reauth", InteractiveOAuthRequired)
	for _, body := range []string{`{"enabled":true}`, `{"enabled":false}`, `not-json`} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPut, "/accounts/72/auto-reauth", strings.NewReader(body)))
		require.Equal(t, http.StatusConflict, rec.Code)
		require.Contains(t, rec.Body.String(), "OAUTH_INTERACTION_REQUIRED")
		require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	}
}
