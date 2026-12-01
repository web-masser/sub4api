package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestParseKyon888EmailLinePreservesImportedJSON(t *testing.T) {
	line := `{"phone":"5550001","email":"user@example.com","password":"password-test","chatgpt_account_id":"account-test","access_token":"access-test","refresh_token":"refresh-test","id_token":"id-test","oai_did":"did-test","plus_1m_free":false,"promo":[],"ua":"ua-test","future_field":"keep"}`

	record, err := parseEmailLine(emailTypeKyon888, line)
	require.NoError(t, err)
	require.Equal(t, emailTypeKyon888, record.Type)
	require.Equal(t, "user@example.com", record.Email)
	require.Equal(t, "5550001", record.Phone)
	require.Equal(t, "account-test", record.ChatGPTAccountID)
	require.Equal(t, line, string(record.Raw))

	credentials := kyon888CredentialsFromRecord(&record)
	require.Equal(t, "access-test", credentials.AccessToken)
	require.Equal(t, "refresh-test", credentials.RefreshToken)
	require.Equal(t, "id-test", credentials.IDToken)
	require.Equal(t, "did-test", credentials.OaiDID)
	require.Equal(t, "ua-test", credentials.UserAgent)
	require.Equal(t, "false", credentials.Plus1MFree)
	require.Equal(t, map[string]any{
		"access_token":       "access-test",
		"refresh_token":      "refresh-test",
		"id_token":           "id-test",
		"email":              "user@example.com",
		"chatgpt_account_id": "account-test",
		"user_agent":         "ua-test",
	}, credentials.accountCredentials())
}

func TestParseKyon888EmailLineRequiresEmail(t *testing.T) {
	_, err := parseEmailLine(emailTypeKyon888, `{"phone":"5550001"}`)
	require.EqualError(t, err, "kyon888 JSON record requires a non-empty email field")

	_, err = parseEmailLine(emailTypeKyon888, `not-json`)
	require.Error(t, err)
	require.Contains(t, err.Error(), "kyon888 format must be one JSON object per line")
}

func TestAuthorizeKyon888AcquireAndPoll(t *testing.T) {
	settings := &emailManagementSettingsStub{values: map[string]string{
		kyon888CDKSettingKey:     "cdk-test",
		kyon888CountrySettingKey: "US",
	}}
	var mu sync.Mutex
	pollCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/acquire":
			var body struct {
				Emails  []string `json:"emails"`
				CDK     string   `json:"cdk"`
				Country string   `json:"country"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode acquire request: %v", err)
				http.Error(w, "invalid request", http.StatusBadRequest)
				return
			}
			if got, want := strings.Join(body.Emails, ","), "User@example.com"; got != want {
				t.Errorf("emails = %q, want %q", got, want)
			}
			if body.CDK != "cdk-test" {
				t.Errorf("cdk = %q, want cdk-test", body.CDK)
			}
			if body.Country != "US" {
				t.Errorf("country = %q, want US", body.Country)
			}
			_, _ = io.WriteString(w, `{"ok":true,"batch_id":"batch-test","job_ids":["job-test"],"accepted":1,"skipped":[]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/batches/batch-test":
			mu.Lock()
			pollCalls++
			call := pollCalls
			mu.Unlock()
			if call == 1 {
				_, _ = io.WriteString(w, `{"ok":true,"id":"batch-test","jobs":[{"ok":true,"id":"job-test","email":"User@example.com","status":"running"}],"summary":{"total":1,"queued":0,"running":1,"ok":0,"error":0}}`)
				return
			}
			_, _ = io.WriteString(w, `{"ok":true,"id":"batch-test","jobs":[{"ok":true,"id":"job-test","email":"User@example.com","status":"ok","credentials":{"access_token":"access-test","refresh_token":"refresh-test","id_token":"id-test","chatgpt_account_id":"account-test","phone":"5550001"}}],"summary":{"total":1,"queued":0,"running":0,"ok":1,"error":0}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	handler := NewEmailManagementHandlerWithEndpoints(settings, server.Client(), "", server.URL)
	handler.kyon888PollInterval = time.Millisecond
	handler.kyon888Timeout = time.Second

	var progressLogs []string
	result, err := handler.authorizeKyon888(context.Background(), []string{" User@example.com ", "user@example.com"}, kyon888AuthorizeOptions{}, func(_ string, message string) {
		progressLogs = append(progressLogs, message)
	})
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Equal(t, "batch-test", result.BatchID)
	require.Len(t, result.Jobs, 1)
	require.Equal(t, "job-test", result.Jobs[0].JobID)
	require.Equal(t, "ok", result.Jobs[0].Status)
	require.Equal(t, "access-test", result.Jobs[0].Credentials.AccessToken)
	require.Equal(t, "refresh-test", result.Jobs[0].Credentials.RefreshToken)
	require.Equal(t, "account-test", result.Jobs[0].Credentials.ChatGPTAccountID)
	require.Contains(t, strings.Join(progressLogs, "\n"), "kyon888 探测 #1")
	require.Contains(t, strings.Join(progressLogs, "\n"), "kyon888 探测 #2")

	mu.Lock()
	require.Equal(t, 2, pollCalls)
	mu.Unlock()
}

func TestAuthorizeKyon888ReturnsTerminalFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/api/acquire" {
			_, _ = io.WriteString(w, `{"ok":true,"batch_id":"batch-failed","job_ids":["job-failed"]}`)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/batches/batch-failed" {
			_, _ = io.WriteString(w, `{"ok":true,"id":"batch-failed","jobs":[{"ok":false,"id":"job-failed","email":"user@example.com","status":"error","error":"invalid mailbox"}],"summary":{"total":1,"queued":0,"running":0,"ok":0,"error":1}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	handler := NewEmailManagementHandlerWithEndpoints(&emailManagementSettingsStub{values: map[string]string{kyon888CDKSettingKey: "cdk-test"}}, server.Client(), "", server.URL)
	handler.kyon888PollInterval = time.Millisecond
	handler.kyon888Timeout = time.Second

	result, err := handler.authorizeKyon888(context.Background(), []string{"user@example.com"}, kyon888AuthorizeOptions{}, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "invalid mailbox")
	require.NotNil(t, result)
	require.Equal(t, "batch-failed", result.BatchID)
	require.Len(t, result.Jobs, 1)
	require.False(t, result.Jobs[0].OK)
}

func TestAuthorizeKyon888IncludesHTTPErrorReasonWithoutSecrets(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/api/acquire" {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"ok":false,"error":"job already exists; cdk=secret-cdk access_token=secret-token","cdk":"secret-cdk","access_token":"secret-token"}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	handler := NewEmailManagementHandlerWithEndpoints(&emailManagementSettingsStub{values: map[string]string{kyon888CDKSettingKey: "cdk-test"}}, server.Client(), "", server.URL)
	handler.kyon888Timeout = time.Second

	result, err := handler.authorizeKyon888(context.Background(), []string{"user@example.com"}, kyon888AuthorizeOptions{}, nil)
	require.Error(t, err)
	require.Nil(t, result)
	require.Contains(t, err.Error(), "HTTP status 409")
	require.Contains(t, err.Error(), "job already exists")
	require.Contains(t, err.Error(), "[redacted]")
	require.NotContains(t, err.Error(), "secret-cdk")
	require.NotContains(t, err.Error(), "secret-token")
}

func TestParseKyon888BatchResponseUsesSummaryOkAsCompletion(t *testing.T) {
	result, state, err := parseKyon888BatchResponse(
		[]byte(`{"ok":true,"id":"batch-test","jobs":[{"ok":true,"id":"job-test","email":"user@example.com","status":"unknown"}],"summary":{"total":1,"queued":0,"running":0,"ok":1,"error":0}}`),
		[]string{"user@example.com"},
		[]string{"job-test"},
		"batch-test",
	)
	require.NoError(t, err)
	require.Equal(t, kyon888PollSuccess, state)
	require.Len(t, result.Jobs, 1)
}

func TestRunKyon888SingleImportsAccountAndPersistsStatus(t *testing.T) {
	settings := &emailManagementSettingsStub{values: map[string]string{kyon888CDKSettingKey: "cdk-test"}}
	state := emailManagementState{
		Version: 1,
		NextID:  2,
		Items: []EmailRecord{{
			ID:    1,
			Type:  emailTypeKyon888,
			Email: "user@example.com",
			Raw:   json.RawMessage(`{"email":"user@example.com","phone":"5550001","access_token":"imported-access","refresh_token":"imported-refresh","chatgpt_account_id":"account-test"}`),
		}},
	}
	encoded, err := json.Marshal(state)
	require.NoError(t, err)
	settings.v = string(encoded)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/api/acquire" {
			_, _ = io.WriteString(w, `{"ok":true,"batch_id":"batch-success","job_ids":["job-success"]}`)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/batches/batch-success" {
			_, _ = io.WriteString(w, `{"ok":true,"id":"batch-success","jobs":[{"ok":true,"id":"job-success","email":"user@example.com","status":"ok","credentials":{"access_token":"fresh-access","refresh_token":"fresh-refresh","chatgpt_account_id":"fresh-account"}}],"summary":{"total":1,"queued":0,"running":0,"ok":1,"error":0}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	handler := NewEmailManagementHandlerWithEndpoints(settings, server.Client(), "", server.URL)
	handler.kyon888PollInterval = time.Millisecond
	handler.kyon888Timeout = time.Second
	adminService := newStubAdminService()
	adminService.accounts = []service.Account{}
	reauthHandler := &ReauthorizeHandler{
		accountHandler: &AccountHandler{adminService: adminService},
		emails:         handler,
	}

	var logs []string
	account, err := reauthHandler.runKyon888Single(
		context.Background(),
		nil,
		&state.Items[0],
		emailReauthorizeOptions{Country: "JP"},
		func(_ string, message string) { logs = append(logs, message) },
	)
	require.NoError(t, err)
	require.NotNil(t, account)
	require.NotEmpty(t, logs)
	require.Len(t, adminService.createdAccounts, 1)
	require.Equal(t, service.PlatformOpenAI, adminService.createdAccounts[0].Platform)
	require.Equal(t, service.AccountTypeOAuth, adminService.createdAccounts[0].Type)
	require.Equal(t, "fresh-access", adminService.createdAccounts[0].Credentials["access_token"])
	require.Equal(t, "fresh-refresh", adminService.createdAccounts[0].Credentials["refresh_token"])
	require.Equal(t, "fresh-account", adminService.createdAccounts[0].Credentials["chatgpt_account_id"])

	record, err := handler.FindEmailRecordByID(context.Background(), 1)
	require.NoError(t, err)
	require.Equal(t, "authorized", record.AuthStatus)
	require.Empty(t, record.AuthError)
	require.Equal(t, "batch-success", record.AuthBatchID)
	require.Equal(t, "job-success", record.AuthJobID)
	require.Contains(t, string(record.AuthRaw), `"status":"ok"`)
	require.Equal(t, "fresh-account", record.ChatGPTAccountID)
}

func TestKyon888DoesNotUpdateNonOpenAIAccount(t *testing.T) {
	settings := &emailManagementSettingsStub{values: map[string]string{kyon888CDKSettingKey: "cdk-test"}}
	handler := NewEmailManagementHandler(settings)
	adminService := newStubAdminService()
	adminService.accounts = []service.Account{{
		ID:       77,
		Name:     "shared@example.com",
		Platform: service.PlatformAnthropic,
		Type:     service.AccountTypeOAuth,
		Extra:    map[string]any{"email": "shared@example.com"},
	}}
	reauthHandler := &ReauthorizeHandler{
		accountHandler: &AccountHandler{adminService: adminService},
		emails:         handler,
	}

	account, err := reauthHandler.createOpenAIAccountFromKyon888(context.Background(), &EmailRecord{
		Email: "shared@example.com",
	}, kyon888Credentials{Email: "shared@example.com", AccessToken: "access-test"})
	require.NoError(t, err)
	require.NotNil(t, account)
	require.Equal(t, 0, adminService.updateAccountCalls)
	require.Len(t, adminService.createdAccounts, 1)
	require.Equal(t, service.PlatformOpenAI, adminService.createdAccounts[0].Platform)
	require.Equal(t, service.AccountTypeOAuth, adminService.createdAccounts[0].Type)
}

func TestKyon888DoesNotUpdateOpenAIApiKeyAccount(t *testing.T) {
	settings := &emailManagementSettingsStub{}
	handler := NewEmailManagementHandler(settings)
	adminService := newStubAdminService()
	adminService.accounts = []service.Account{{
		ID:          78,
		Name:        "api-key@example.com",
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeAPIKey,
		Credentials: map[string]any{"api_key": "api-key-test"},
		Extra:       map[string]any{"email": "api-key@example.com"},
	}}
	reauthHandler := &ReauthorizeHandler{
		accountHandler: &AccountHandler{adminService: adminService},
		emails:         handler,
	}

	account, err := reauthHandler.createOpenAIAccountFromKyon888(context.Background(), &EmailRecord{
		Email: "api-key@example.com",
	}, kyon888Credentials{Email: "api-key@example.com", AccessToken: "access-test"})
	require.NoError(t, err)
	require.NotNil(t, account)
	require.Equal(t, 0, adminService.updateAccountCalls)
	require.Len(t, adminService.createdAccounts, 1)
	require.Equal(t, service.PlatformOpenAI, adminService.createdAccounts[0].Platform)
	require.Equal(t, service.AccountTypeOAuth, adminService.createdAccounts[0].Type)
}

func TestKyon888FailurePersistsFailedStatus(t *testing.T) {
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

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && r.URL.Path == "/api/acquire" {
			_, _ = io.WriteString(w, `{"ok":true,"batch_id":"batch-failed","job_ids":["job-failed"]}`)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/batches/batch-failed" {
			_, _ = io.WriteString(w, `{"ok":true,"jobs":[{"ok":false,"id":"job-failed","email":"user@example.com","status":"error","error":"invalid mailbox"}],"summary":{"total":1,"queued":0,"running":0,"ok":0,"error":1}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	handler := NewEmailManagementHandlerWithEndpoints(settings, server.Client(), "", server.URL)
	handler.kyon888PollInterval = time.Millisecond
	handler.kyon888Timeout = time.Second
	reauthHandler := &ReauthorizeHandler{
		accountHandler: &AccountHandler{adminService: newStubAdminService()},
		emails:         handler,
	}

	_, err = reauthHandler.runKyon888Single(
		context.Background(),
		nil,
		&state.Items[0],
		emailReauthorizeOptions{},
		func(_ string, _ string) {},
	)
	require.Error(t, err)

	record, err := handler.FindEmailRecordByID(context.Background(), 1)
	require.NoError(t, err)
	require.Equal(t, "failed", record.AuthStatus)
	require.Contains(t, record.AuthError, "invalid mailbox")
	require.Equal(t, "batch-failed", record.AuthBatchID)
	require.Equal(t, "job-failed", record.AuthJobID)
}
