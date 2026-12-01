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

	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestAutoReauthResolvePickupMatchesKyon888EmailRecord(t *testing.T) {
	settings := &emailManagementSettingsStub{values: map[string]string{kyon888CDKSettingKey: "cdk-test"}}
	state := emailManagementState{
		Version: 1,
		NextID:  2,
		Items: []EmailRecord{{
			ID:    1,
			Type:  emailTypeKyon888,
			Email: "user@example.com",
			Raw:   json.RawMessage(`{"email":"user@example.com","access_token":"old-access"}`),
		}},
	}
	encoded, err := json.Marshal(state)
	require.NoError(t, err)
	settings.v = string(encoded)

	svc := &AutoReauthService{emails: NewEmailManagementHandler(settings)}
	methodID, group, pickupRaw, err := svc.resolvePickup(context.Background(), &service.Account{
		ID:          42,
		Name:        "user@example.com",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Credentials: map[string]any{"email": "user@example.com"},
		Extra:       map[string]any{},
	})
	require.NoError(t, err)
	require.Equal(t, emailTypeKyon888, methodID)
	require.Equal(t, emailTypeKyon888, group)
	require.Equal(t, "user@example.com", pickupRaw)
}

func TestAutoReauthResolvePickupMatchesCamodelAsMicrosoft(t *testing.T) {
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

	svc := &AutoReauthService{emails: NewEmailManagementHandler(settings)}
	methodID, group, pickupRaw, err := svc.resolvePickup(context.Background(), &service.Account{
		ID:          42,
		Name:        "camodel@outlook.com",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Credentials: map[string]any{"email": "camodel@outlook.com"},
		Extra:       map[string]any{},
	})
	require.NoError(t, err)
	require.Equal(t, "microsoft_auto", methodID)
	require.Equal(t, emailTypeMicrosoft, group)
	require.Equal(t, "camodel@outlook.com----pw----client----tok", pickupRaw)
}

func TestAutoReauthRunKyon888UpdatesExistingAccount(t *testing.T) {
	settings := &emailManagementSettingsStub{values: map[string]string{kyon888CDKSettingKey: "cdk-test"}}
	state := emailManagementState{
		Version: 1,
		NextID:  2,
		Items: []EmailRecord{{
			ID:               1,
			Type:             emailTypeKyon888,
			Email:            "user@example.com",
			Phone:            "5550001",
			ChatGPTAccountID: "account-test",
			Raw:              json.RawMessage(`{"email":"user@example.com","phone":"5550001","access_token":"old-access","chatgpt_account_id":"account-test"}`),
		}},
	}
	encoded, err := json.Marshal(state)
	require.NoError(t, err)
	settings.v = string(encoded)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/acquire":
			var body struct {
				Emails []string `json:"emails"`
				CDK    string   `json:"cdk"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
			require.Equal(t, []string{"user@example.com"}, body.Emails)
			require.Equal(t, "cdk-test", body.CDK)
			_, _ = io.WriteString(w, `{"ok":true,"batch_id":"batch-success","job_ids":["job-success"]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/batches/batch-success":
			_, _ = io.WriteString(w, `{"ok":true,"id":"batch-success","jobs":[{"ok":true,"id":"job-success","email":"user@example.com","status":"ok","credentials":{"access_token":"fresh-access","refresh_token":"fresh-refresh","chatgpt_account_id":"fresh-account","phone":"5550002"}}],"summary":{"total":1,"queued":0,"running":0,"ok":1,"error":0}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	handler := NewEmailManagementHandlerWithEndpoints(settings, server.Client(), "", server.URL)
	handler.kyon888PollInterval = time.Millisecond
	handler.kyon888Timeout = time.Second
	adminService := newStubAdminService()
	adminService.getAccountResult = &service.Account{
		ID:          42,
		Name:        "user@example.com",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Credentials: map[string]any{"email": "user@example.com"},
		Extra:       map[string]any{"email": "user@example.com"},
	}
	svc := &AutoReauthService{admin: adminService, emails: handler}
	var logs []string

	err = svc.runKyon888AutoReauth(context.Background(), 42, &service.Account{
		ID:          42,
		Name:        "user@example.com",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Credentials: map[string]any{"email": "user@example.com"},
		Extra:       map[string]any{"email": "user@example.com"},
	}, "", func(_ string, message string) {
		logs = append(logs, message)
	})
	require.NoError(t, err)
	require.Contains(t, strings.Join(logs, "\n"), "kyon888 探测 #1")
	require.Equal(t, 1, adminService.updateAccountCalls)
	require.Equal(t, service.AccountTypeOAuth, adminService.lastUpdateAccountInput.Type)
	require.Equal(t, service.StatusActive, adminService.lastUpdateAccountInput.Status)
	require.Equal(t, "fresh-access", adminService.lastUpdateAccountInput.Credentials["access_token"])
	require.Equal(t, "fresh-refresh", adminService.lastUpdateAccountInput.Credentials["refresh_token"])
	require.Equal(t, "fresh-account", adminService.lastUpdateAccountInput.Credentials["chatgpt_account_id"])
	require.Equal(t, int64(42), adminService.lastUpdateAccountExtraID)
	require.Equal(t, "kyon888", adminService.lastUpdateAccountExtra["auth_provider"])
	require.Equal(t, "fresh-account", adminService.lastUpdateAccountExtra["chatgpt_account_id"])

	record, err := handler.FindEmailRecordByID(context.Background(), 1)
	require.NoError(t, err)
	require.Equal(t, "authorized", record.AuthStatus)
	require.Empty(t, record.AuthError)
	require.Equal(t, "batch-success", record.AuthBatchID)
	require.Equal(t, "job-success", record.AuthJobID)
	require.Equal(t, "fresh-account", record.ChatGPTAccountID)
	require.Equal(t, "5550002", record.Phone)
}
