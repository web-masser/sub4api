package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func setupAutoReauthRouter(adminSvc *stubAdminService) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	accountHandler := NewAccountHandler(adminSvc, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	router.PUT("/api/v1/admin/accounts/:id/auto-reauth", accountHandler.SetAutoReauth)
	return router
}

func openAIOAuthAccount(id int64) *service.Account {
	account := service.Account{
		ID:       id,
		Name:     "muse.tannin-7l@icloud.com",
		Platform: service.PlatformOpenAI,
		Type:     service.AccountTypeOAuth,
		Status:   service.StatusActive,
	}
	account.Extra = map[string]any{"pickup_method": "ac_latest", "pickup_group": "ac"}
	return &account
}

func TestSetAutoReauthEnabled(t *testing.T) {
	adminSvc := newStubAdminService()
	adminSvc.getAccountResult = openAIOAuthAccount(72)
	router := setupAutoReauthRouter(adminSvc)

	body, _ := json.Marshal(map[string]any{"enabled": true})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/accounts/72/auto-reauth", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	var resp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, float64(0), resp["code"])
	data, ok := resp["data"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, true, data["auto_reauth_enabled"])
	require.Equal(t, service.AutoReauthStatusChecking, data["auto_reauth_status"])
	require.Equal(t, 1, adminSvc.updateAccountExtraCalls)
}

func TestSetAutoReauthDisabled(t *testing.T) {
	adminSvc := newStubAdminService()
	adminSvc.getAccountResult = openAIOAuthAccount(72)
	router := setupAutoReauthRouter(adminSvc)

	body, _ := json.Marshal(map[string]any{"enabled": false})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/accounts/72/auto-reauth", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	var resp map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	require.Equal(t, float64(0), resp["code"])
	data, ok := resp["data"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, service.AutoReauthStatusNone, data["auto_reauth_status"])
	require.Equal(t, 1, adminSvc.updateAccountExtraCalls)
}

func TestSetAutoReauthRejectsNonOpenAIOAuth(t *testing.T) {
	adminSvc := newStubAdminService()
	adminSvc.getAccountResult = &service.Account{
		ID:       3,
		Name:     "anthropic account",
		Platform: service.PlatformAnthropic,
		Type:     service.AccountTypeOAuth,
		Status:   service.StatusActive,
	}
	router := setupAutoReauthRouter(adminSvc)

	body, _ := json.Marshal(map[string]any{"enabled": true})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/accounts/3/auto-reauth", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	// 非 openai 账号不应写 extra
	require.Equal(t, 0, adminSvc.updateAccountExtraCalls)
}

func TestSetAutoReauthInvalidBody(t *testing.T) {
	adminSvc := newStubAdminService()
	adminSvc.getAccountResult = openAIOAuthAccount(72)
	router := setupAutoReauthRouter(adminSvc)

	// 非 JSON body 触发 ShouldBindJSON 失败 → 400
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/accounts/72/auto-reauth", bytes.NewReader([]byte("not-json")))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	require.Equal(t, 0, adminSvc.updateAccountExtraCalls)
}
