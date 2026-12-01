package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/reauthorize"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestReauthorizeMatchMatchesKyon888EmailRecord(t *testing.T) {
	settings := &emailManagementSettingsStub{values: map[string]string{kyon888CDKSettingKey: "cdk-test"}}
	state := emailManagementState{
		Version: 1,
		NextID:  2,
		Items: []EmailRecord{{
			ID:    1,
			Type:  emailTypeKyon888,
			Email: "AlexisFry25862Uh@outlook.com",
			Raw:   json.RawMessage(`{"email":"AlexisFry25862Uh@outlook.com","access_token":"old-access"}`),
		}},
	}
	encoded, err := json.Marshal(state)
	require.NoError(t, err)
	settings.v = string(encoded)

	adminService := newStubAdminService()
	adminService.getAccountResult = &service.Account{
		ID:          42,
		Name:        "AlexisFry25862Uh@outlook.com",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Credentials: map[string]any{"email": "AlexisFry25862Uh@outlook.com"},
		Extra:       map[string]any{},
	}
	handler := NewReauthorizeHandler(
		reauthorize.NewService(),
		&AccountHandler{adminService: adminService},
		NewEmailManagementHandler(settings),
	)
	router := reauthorizeKyon888TestRouter(handler)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/accounts/42/reauthorize-match", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var response struct {
		Data struct {
			Matched    bool   `json:"matched"`
			MethodID   string `json:"method_id"`
			Group      string `json:"group"`
			PickupInfo string `json:"pickup_info"`
			Error      string `json:"error"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.True(t, response.Data.Matched, response.Data.Error)
	require.Equal(t, emailTypeKyon888, response.Data.MethodID)
	require.Equal(t, emailTypeKyon888, response.Data.Group)
	require.Equal(t, "AlexisFry25862Uh@outlook.com", response.Data.PickupInfo)
}

func TestReauthorizeMatchMatchesCamodelAsMicrosoft(t *testing.T) {
	settings := &emailManagementSettingsStub{}
	state := emailManagementState{
		Version: 1,
		NextID:  2,
		Items: []EmailRecord{{
			ID:       1,
			Type:     emailTypeCamodel,
			Email:    "camodel@outlook.com",
			Password: "pw",
			ClientID: "client",
			Token:    "tok",
			Code:     "FREE-VLRG-YQMX-3S4U",
		}},
	}
	encoded, err := json.Marshal(state)
	require.NoError(t, err)
	settings.v = string(encoded)

	adminService := newStubAdminService()
	adminService.getAccountResult = &service.Account{
		ID:          42,
		Name:        "camodel@outlook.com",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Credentials: map[string]any{"email": "camodel@outlook.com"},
		Extra:       map[string]any{},
	}
	handler := NewReauthorizeHandler(
		reauthorize.NewService(),
		&AccountHandler{adminService: adminService},
		NewEmailManagementHandler(settings),
	)
	router := reauthorizeKyon888TestRouter(handler)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/accounts/42/reauthorize-match", nil))
	require.Equal(t, http.StatusOK, w.Code)

	var response struct {
		Data struct {
			Matched    bool   `json:"matched"`
			MethodID   string `json:"method_id"`
			Group      string `json:"group"`
			PickupInfo string `json:"pickup_info"`
			Error      string `json:"error"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	require.True(t, response.Data.Matched, response.Data.Error)
	require.Equal(t, "microsoft_auto", response.Data.MethodID)
	require.Equal(t, emailTypeMicrosoft, response.Data.Group)
	require.Equal(t, "camodel@outlook.com----pw----client----tok", response.Data.PickupInfo)
}

func TestAccountReauthorizeAutoRunsKyon888AndUpdatesCurrentAccount(t *testing.T) {
	t.Setenv("DATA_DIR", t.TempDir())
	settings := &emailManagementSettingsStub{values: map[string]string{kyon888CDKSettingKey: "cdk-test"}}
	state := emailManagementState{
		Version: 1,
		NextID:  2,
		Items: []EmailRecord{{
			ID:               1,
			Type:             emailTypeKyon888,
			Email:            "AlexisFry25862Uh@outlook.com",
			Phone:            "5550001",
			ChatGPTAccountID: "old-account",
			Raw:              json.RawMessage(`{"email":"AlexisFry25862Uh@outlook.com","phone":"5550001","access_token":"old-access","chatgpt_account_id":"old-account"}`),
		}},
	}
	encoded, err := json.Marshal(state)
	require.NoError(t, err)
	settings.v = string(encoded)

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/acquire":
			var body struct {
				Emails []string `json:"emails"`
				CDK    string   `json:"cdk"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			require.Equal(t, []string{"AlexisFry25862Uh@outlook.com"}, body.Emails)
			require.Equal(t, "cdk-test", body.CDK)
			_, _ = io.WriteString(w, `{"ok":true,"batch_id":"batch-success","job_ids":["job-success"]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/batches/batch-success":
			_, _ = io.WriteString(w, `{"ok":true,"id":"batch-success","jobs":[{"ok":true,"id":"job-success","email":"AlexisFry25862Uh@outlook.com","status":"ok","credentials":{"access_token":"fresh-access","refresh_token":"fresh-refresh","chatgpt_account_id":"fresh-account","phone":"5550002"}}],"summary":{"total":1,"queued":0,"running":0,"ok":1,"error":0}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()

	emailHandler := NewEmailManagementHandlerWithEndpoints(settings, provider.Client(), "", provider.URL)
	emailHandler.kyon888PollInterval = time.Millisecond
	emailHandler.kyon888Timeout = time.Second

	adminService := newStubAdminService()
	adminService.getAccountResult = &service.Account{
		ID:          42,
		Name:        "AlexisFry25862Uh@outlook.com",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Status:      service.StatusError,
		Credentials: map[string]any{"email": "AlexisFry25862Uh@outlook.com"},
		Extra:       map[string]any{"email": "AlexisFry25862Uh@outlook.com"},
	}
	reauthService := reauthorize.NewService()
	handler := NewReauthorizeHandler(
		reauthService,
		&AccountHandler{adminService: adminService},
		emailHandler,
	)
	router := reauthorizeKyon888TestRouter(handler)

	req := httptest.NewRequest(http.MethodPost, "/accounts/42/reauthorize", strings.NewReader(`{"method":"auto"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	body := w.Body.String()
	require.Contains(t, body, "kyon888 探测 #1")
	require.Contains(t, body, `"success":true`)

	require.Equal(t, 1, adminService.updateAccountCalls)
	require.Equal(t, service.AccountTypeOAuth, adminService.lastUpdateAccountInput.Type)
	require.Equal(t, service.StatusActive, adminService.lastUpdateAccountInput.Status)
	require.Equal(t, "fresh-access", adminService.lastUpdateAccountInput.Credentials["access_token"])
	require.Equal(t, "fresh-refresh", adminService.lastUpdateAccountInput.Credentials["refresh_token"])
	require.Equal(t, "fresh-account", adminService.lastUpdateAccountInput.Credentials["chatgpt_account_id"])
	require.Equal(t, int64(42), adminService.lastUpdateAccountExtraID)
	require.Equal(t, emailTypeKyon888, adminService.lastUpdateAccountExtra["auth_provider"])
	require.Equal(t, emailTypeKyon888, adminService.lastUpdateAccountExtra["pickup_group"])
	require.Equal(t, emailTypeKyon888, adminService.lastUpdateAccountExtra["pickup_method"])
	require.Equal(t, "AlexisFry25862Uh@outlook.com", adminService.lastUpdateAccountExtra["pickup_info"])
	require.Equal(t, "fresh-account", adminService.lastUpdateAccountExtra["chatgpt_account_id"])
	require.Equal(t, 1, adminService.setAccountSchedulableCalls)
	require.True(t, adminService.lastSchedulableValue)

	job := reauthService.Job(42)
	require.Equal(t, "success", job.Status)
	require.Equal(t, emailTypeKyon888, job.Method)
	require.NotEmpty(t, job.Log)

	record, err := emailHandler.FindEmailRecordByID(context.Background(), 1)
	require.NoError(t, err)
	require.Equal(t, "authorized", record.AuthStatus)
	require.Empty(t, record.AuthError)
	require.Equal(t, "batch-success", record.AuthBatchID)
	require.Equal(t, "job-success", record.AuthJobID)
	require.Equal(t, "fresh-account", record.ChatGPTAccountID)
	require.Equal(t, "5550002", record.Phone)
}

func reauthorizeKyon888TestRouter(h *ReauthorizeHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/accounts/:id/reauthorize-match", h.ReauthorizeMatch)
	router.POST("/accounts/:id/reauthorize", h.Reauthorize)
	return router
}
