package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type emailManagementSettingsStub struct {
	mu     sync.Mutex
	v      string
	values map[string]string
}

func (s *emailManagementSettingsStub) Get(context.Context, string) (*service.Setting, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.v == "" {
		return nil, service.ErrSettingNotFound
	}
	return &service.Setting{Key: emailManagementSettingKey, Value: s.v}, nil
}
func (s *emailManagementSettingsStub) GetValue(ctx context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key == emailManagementSettingKey {
		if s.v == "" {
			return "", service.ErrSettingNotFound
		}
		return s.v, nil
	}
	if value, ok := s.values[key]; ok {
		return value, nil
	}
	return "", service.ErrSettingNotFound
}
func (s *emailManagementSettingsStub) Set(_ context.Context, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key == emailManagementSettingKey {
		s.v = value
	} else {
		if s.values == nil {
			s.values = make(map[string]string)
		}
		s.values[key] = value
	}
	return nil
}
func (s *emailManagementSettingsStub) GetMultiple(context.Context, []string) (map[string]string, error) {
	return map[string]string{}, nil
}
func (s *emailManagementSettingsStub) SetMultiple(context.Context, map[string]string) error {
	return nil
}
func (s *emailManagementSettingsStub) GetAll(context.Context) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	values := make(map[string]string, len(s.values)+1)
	for key, value := range s.values {
		values[key] = value
	}
	if s.v != "" {
		values[emailManagementSettingKey] = s.v
	}
	return values, nil
}
func (s *emailManagementSettingsStub) Delete(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if key == emailManagementSettingKey {
		s.v = ""
	} else {
		delete(s.values, key)
	}
	return nil
}

func emailManagementRouter(h *EmailManagementHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/emails", h.List)
	r.GET("/emails/kyon888/config", h.GetKyon888Config)
	r.PUT("/emails/kyon888/config", h.UpdateKyon888Config)
	r.POST("/emails/kyon888/cdk/check", h.CheckKyon888CDK)
	r.GET("/emails/:id", h.Get)
	r.POST("/emails/import", h.Import)
	r.POST("/emails/ac/refresh-all", h.RefreshAllAC)
	r.POST("/emails/camodel/refresh-all", h.RefreshAllCamodel)
	r.DELETE("/emails/batches/:batch_id", h.DeleteBatch)
	r.DELETE("/emails", h.Clear)
	r.DELETE("/emails/:id", h.Delete)
	r.POST("/emails/:id/refresh", h.Refresh)
	r.GET("/emails/:id/change-2fa/log", h.GetChange2FALog)
	r.POST("/emails/:id/change-2fa/cancel", h.CancelChange2FA)
	r.POST("/emails/:id/change-2fa", h.Change2FA)
	return r
}

func TestEmailManagementKyon888ConfigKeepsSecretOutOfResponse(t *testing.T) {
	settings := &emailManagementSettingsStub{}
	h := NewEmailManagementHandler(settings)
	r := emailManagementRouter(h)

	req := httptest.NewRequest(http.MethodPut, "/emails/kyon888/config", strings.NewReader(`{"cdk":"cdk-secret","country":"us"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.NotContains(t, w.Body.String(), "cdk-secret")
	var saved struct {
		Data kyon888ConfigResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &saved))
	require.True(t, saved.Data.CDKConfigured)
	require.Equal(t, "US", saved.Data.Country)

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/emails/kyon888/config", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.NotContains(t, w.Body.String(), "cdk-secret")
	var loaded struct {
		Data kyon888ConfigResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &loaded))
	require.True(t, loaded.Data.CDKConfigured)
	require.Equal(t, "US", loaded.Data.Country)
}

func TestEmailManagementKyon888CDKCheckUsesConfiguredSecret(t *testing.T) {
	settings := &emailManagementSettingsStub{values: map[string]string{kyon888CDKSettingKey: "cdk-secret"}}
	var requestCDK string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "/api/cdk/check", r.URL.Path)
		var body map[string]string
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		requestCDK = body["cdk"]
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true,"remaining":15,"quota":20,"used":5}`)
	}))
	defer server.Close()

	h := NewEmailManagementHandlerWithEndpoints(settings, server.Client(), "", server.URL)
	r := emailManagementRouter(h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/emails/kyon888/cdk/check", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, "cdk-secret", requestCDK)
	require.NotContains(t, w.Body.String(), "cdk-secret")

	var checked struct {
		Data kyon888CDKQuotaResponse `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &checked))
	require.True(t, checked.Data.CDKConfigured)
	require.True(t, checked.Data.OK)
	require.Equal(t, 15, checked.Data.Remaining)
	require.Equal(t, 20, checked.Data.Quota)
	require.Equal(t, 5, checked.Data.Used)
	require.False(t, checked.Data.CheckedAt.IsZero())
}

func TestEmailManagementImportListDeleteAndClear(t *testing.T) {
	settings := &emailManagementSettingsStub{}
	h := NewEmailManagementHandler(settings)
	r := emailManagementRouter(h)

	body := `{"type":"microsoft","content":"a@example.com----pw----client----tok\n\n"}`
	req := httptest.NewRequest(http.MethodPost, "/emails/import", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	var imported struct {
		Data struct {
			Imported int `json:"imported"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &imported))
	require.Equal(t, 1, imported.Data.Imported)

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/emails?type=microsoft", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var listed struct {
		Data struct {
			Items []EmailRecord `json:"items"`
			Total int           `json:"total"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &listed))
	require.Equal(t, 1, listed.Data.Total)
	require.Equal(t, "a@example.com", listed.Data.Items[0].Email)

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/emails/1", nil))
	require.Equal(t, http.StatusOK, w.Code)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/emails", nil))
	require.Equal(t, http.StatusOK, w.Code)
}

func TestEmailManagementACRedeemAndRefresh(t *testing.T) {
	settings := &emailManagementSettingsStub{}
	var calls int
	acServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		require.Equal(t, http.MethodPost, r.Method)
		require.Equal(t, "application/json", r.Header.Get("Content-Type"))
		requestBody, _ := io.ReadAll(r.Body)
		require.Contains(t, string(requestBody), `"code":"FREE-AAAA-BBBB-CCCC"`)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"redeemed","resultToken":"card_test","account":{"email":"mail@icloud.com"},"mailbox":{"email":"mail@icloud.com","hasPickup":true}}`)
	}))
	defer acServer.Close()
	h := NewEmailManagementHandlerWithHTTP(settings, acServer.Client(), acServer.URL)
	r := emailManagementRouter(h)

	req := httptest.NewRequest(http.MethodPost, "/emails/import", strings.NewReader(`{"type":"ac","content":"FREE-AAAA-BBBB-CCCC"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, 1, calls)
	var imported struct {
		Data struct {
			Items []EmailRecord `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &imported))
	require.Equal(t, "mail@icloud.com", imported.Data.Items[0].Email)
	require.Equal(t, "card_test", imported.Data.Items[0].ResultToken)
	require.NotEmpty(t, imported.Data.Items[0].Raw)

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/emails/1/refresh", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, 2, calls)
}

func TestEmailManagementCamodelRedeemAndRefresh(t *testing.T) {
	settings := &emailManagementSettingsStub{}
	var calls int
	acServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		require.Equal(t, http.MethodPost, r.Method)
		requestBody, _ := io.ReadAll(r.Body)
		require.Contains(t, string(requestBody), `"code":"FREE-VLRG-YQMX-3S4U"`)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"status":"redeemed",
			"resultToken":"card_camodel",
			"account":{"email":"bczdkwmsfx@outlook.com"},
			"mailbox":{
				"email":"bczdkwmsfx@outlook.com",
				"hasPickup":true,
				"outlook":{
					"email":"bczdkwmsfx@outlook.com",
					"password":"nquisdgbibla7",
					"clientId":"9e5f94bc-e8a4-4e73-b8be-63364c29d753",
					"refreshToken":"M.C517_SN1.0.U.token",
					"line":"bczdkwmsfx@outlook.com----nquisdgbibla7----9e5f94bc-e8a4-4e73-b8be-63364c29d753----M.C517_SN1.0.U.token"
				}
			}
		}`)
	}))
	defer acServer.Close()
	h := NewEmailManagementHandlerWithHTTP(settings, acServer.Client(), acServer.URL)
	r := emailManagementRouter(h)

	req := httptest.NewRequest(http.MethodPost, "/emails/import", strings.NewReader(`{"type":"camodel","content":"FREE-VLRG-YQMX-3S4U"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, 1, calls)
	var imported struct {
		Data struct {
			Items []EmailRecord `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &imported))
	item := imported.Data.Items[0]
	require.Equal(t, emailTypeCamodel, item.Type)
	require.Equal(t, "FREE-VLRG-YQMX-3S4U", item.Code)
	require.Equal(t, "bczdkwmsfx@outlook.com", item.Email)
	require.Equal(t, "nquisdgbibla7", item.Password)
	require.Equal(t, "9e5f94bc-e8a4-4e73-b8be-63364c29d753", item.ClientID)
	require.Equal(t, "M.C517_SN1.0.U.token", item.Token)
	require.Equal(t, "card_camodel", item.ResultToken)
	require.Equal(t, "redeemed", item.Status)

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/emails/1/refresh", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, 2, calls)
}

func TestEmailManagementCamodelRefreshAll(t *testing.T) {
	settings := &emailManagementSettingsStub{}
	initial := emailManagementState{
		Version: 1,
		NextID:  3,
		Items: []EmailRecord{
			{ID: 1, Type: emailTypeCamodel, Code: "FREE-VLRG-YQMX-3S4U", Status: "redeemed", Email: "old@example.com"},
			{ID: 2, Type: emailTypeAC, Code: "FREE-AAAA-BBBB-CCCC", Status: "redeemed", Email: "keep-ac@example.com"},
		},
	}
	encoded, err := json.Marshal(initial)
	require.NoError(t, err)
	settings.v = string(encoded)

	var calls int
	acServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"status":"redeemed",
			"resultToken":"card_camodel_batch",
			"account":{"email":"fresh@outlook.com"},
			"mailbox":{"email":"fresh@outlook.com","outlook":{"line":"fresh@outlook.com----pw----client----tok"}}
		}`)
	}))
	defer acServer.Close()
	h := NewEmailManagementHandlerWithHTTP(settings, acServer.Client(), acServer.URL)
	r := emailManagementRouter(h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/emails/camodel/refresh-all", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, 1, calls)
	var result struct {
		Data struct {
			Items     []EmailRecord `json:"items"`
			Total     int           `json:"total"`
			Refreshed int           `json:"refreshed"`
			Failed    int           `json:"failed"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	require.Equal(t, 1, result.Data.Total)
	require.Equal(t, 1, result.Data.Refreshed)
	require.Equal(t, 0, result.Data.Failed)
	require.Equal(t, "fresh@outlook.com", result.Data.Items[0].Email)
	require.Equal(t, "pw", result.Data.Items[0].Password)
	require.Equal(t, "client", result.Data.Items[0].ClientID)
	require.Equal(t, "tok", result.Data.Items[0].Token)
}

func TestEmailManagementCamodelRedeemRequiresOutlook(t *testing.T) {
	settings := &emailManagementSettingsStub{}
	acServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"redeemed","resultToken":"card_missing","account":{"email":"mail@outlook.com"},"mailbox":{"email":"mail@outlook.com"}}`)
	}))
	defer acServer.Close()
	h := NewEmailManagementHandlerWithHTTP(settings, acServer.Client(), acServer.URL)
	r := emailManagementRouter(h)

	req := httptest.NewRequest(http.MethodPost, "/emails/import", strings.NewReader(`{"type":"camodel","content":"FREE-VLRG-YQMX-3S4U"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	var imported struct {
		Data struct {
			Items []EmailRecord `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &imported))
	require.Equal(t, "error", imported.Data.Items[0].Status)
	require.Contains(t, imported.Data.Items[0].Error, "mailbox.outlook")
}

func TestEmailManagementACRefreshAll(t *testing.T) {
	settings := &emailManagementSettingsStub{}
	initial := emailManagementState{
		Version: 1,
		NextID:  3,
		Items: []EmailRecord{
			{ID: 1, Type: emailTypeAC, Code: "FREE-AAAA-BBBB-CCCC", Status: "redeemed", Email: "old-one@example.com"},
			{ID: 2, Type: emailTypeAC, Code: "FREE-DDDD-EEEE-FFFF", Status: "error", Error: "previous failure"},
			{ID: 3, Type: emailTypeMicrosoft, Email: "keep@example.com", Status: "imported"},
		},
	}
	encoded, err := json.Marshal(initial)
	require.NoError(t, err)
	settings.v = string(encoded)

	var calls int
	acServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		requestBody, readErr := io.ReadAll(r.Body)
		require.NoError(t, readErr)
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(requestBody), "FREE-DDDD-EEEE-FFFF") {
			_, _ = io.WriteString(w, `{"status":"invalid","message":"already redeemed"}`)
			return
		}
		_, _ = io.WriteString(w, `{"status":"redeemed","resultToken":"card_batch","account":{"email":"fresh@example.com"},"mailbox":{"email":"fresh@example.com","hasPickup":true}}`)
	}))
	defer acServer.Close()
	h := NewEmailManagementHandlerWithHTTP(settings, acServer.Client(), acServer.URL)
	r := emailManagementRouter(h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/emails/ac/refresh-all", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.Equal(t, 2, calls)
	var result struct {
		Data struct {
			Items     []EmailRecord    `json:"items"`
			Total     int              `json:"total"`
			Refreshed int              `json:"refreshed"`
			Failed    int              `json:"failed"`
			Failures  []refreshFailure `json:"failures"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	require.Equal(t, 2, result.Data.Total)
	require.Equal(t, 1, result.Data.Refreshed)
	require.Equal(t, 1, result.Data.Failed)
	require.Len(t, result.Data.Failures, 1)
	require.Equal(t, int64(2), result.Data.Failures[0].ID)
	require.Len(t, result.Data.Items, 2)
	require.Equal(t, "fresh@example.com", result.Data.Items[0].Email)
	require.Equal(t, "redeemed", result.Data.Items[0].Status)
	require.Equal(t, "error", result.Data.Items[1].Status)
	require.Contains(t, string(result.Data.Items[1].Raw), "already redeemed")

	// Verify the non-AC record was not included or modified and both AC states
	// were persisted by the single batch save.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/emails", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var listed struct {
		Data struct {
			Items []EmailRecord `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &listed))
	require.Len(t, listed.Data.Items, 3)
}

func TestEmailManagementACRedeemNestedResult(t *testing.T) {
	settings := &emailManagementSettingsStub{}
	acServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, http.MethodPost, r.Method)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{
			"status":"succeeded",
			"result":{
				"status":"redeemed",
				"resultToken":"card_12898_00edf38546f318abd47a9cf5b8be8f9d",
				"account":{"email":"volley_beliefs_9k@icloud.com","productName":"Free 账号","planType":"free"},
				"mailbox":{"email":"volley_beliefs_9k@icloud.com","hasPickup":true,"provider":"wdmail"}
			}
		}`)
	}))
	defer acServer.Close()
	h := NewEmailManagementHandlerWithHTTP(settings, acServer.Client(), acServer.URL)
	r := emailManagementRouter(h)

	req := httptest.NewRequest(http.MethodPost, "/emails/import", strings.NewReader(`{"type":"ac","content":"FREE-GR5V-885K-BWGT"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	var imported struct {
		Data struct {
			Items []EmailRecord `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &imported))
	require.Len(t, imported.Data.Items, 1)
	require.Equal(t, "volley_beliefs_9k@icloud.com", imported.Data.Items[0].Email)
	require.Equal(t, "card_12898_00edf38546f318abd47a9cf5b8be8f9d", imported.Data.Items[0].ResultToken)
	require.Equal(t, "redeemed", imported.Data.Items[0].Status)
}

func TestEmailManagementRejectsMalformedLines(t *testing.T) {
	h := NewEmailManagementHandler(&emailManagementSettingsStub{})
	r := emailManagementRouter(h)
	req := httptest.NewRequest(http.MethodPost, "/emails/import", strings.NewReader(`{"type":"icloud","content":"only-one-part"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestEmailManagementImports2FARecords(t *testing.T) {
	settings := &emailManagementSettingsStub{}
	h := NewEmailManagementHandler(settings)
	r := emailManagementRouter(h)

	body := `{"type":"2fa","content":"selenaspayd6300@outlook.com----oqb4cbS4n1dcOn#HA1!----5POUCBZNE3XZUPAZUIGWJIO26FHJ7BU2"}`
	req := httptest.NewRequest(http.MethodPost, "/emails/import", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	require.Equal(t, http.StatusOK, w.Code)
	var imported struct {
		Data struct {
			Items []EmailRecord `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &imported))
	require.Len(t, imported.Data.Items, 1)
	item := imported.Data.Items[0]
	require.Equal(t, emailType2FA, item.Type)
	require.Equal(t, "selenaspayd6300@outlook.com", item.Email)
	require.Equal(t, "oqb4cbS4n1dcOn#HA1!", item.Password)
	require.Equal(t, "5POUCBZNE3XZUPAZUIGWJIO26FHJ7BU2", item.TotpSecret)
}

func TestEmailManagementRejectsInvalid2FASecret(t *testing.T) {
	h := NewEmailManagementHandler(&emailManagementSettingsStub{})
	r := emailManagementRouter(h)
	req := httptest.NewRequest(http.MethodPost, "/emails/import", strings.NewReader(`{"type":"2fa","content":"a@example.com----pw----not-base32"}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code)
}

func TestEmailManagementImportsCreateIndependentBatchesAndDeleteBatch(t *testing.T) {
	settings := &emailManagementSettingsStub{}
	h := NewEmailManagementHandler(settings)
	r := emailManagementRouter(h)

	importBatch := func(name, content string) EmailBatch {
		req := httptest.NewRequest(http.MethodPost, "/emails/import", strings.NewReader(fmt.Sprintf(
			`{"type":"microsoft","batch_name":%q,"content":%q}`, name, content)))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code)
		var payload struct {
			Data struct {
				Batch    EmailBatch `json:"batch"`
				Imported int        `json:"imported"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &payload))
		require.Equal(t, len(strings.Split(content, "\n")), payload.Data.Imported)
		require.Equal(t, name, payload.Data.Batch.BatchName)
		require.NotEmpty(t, payload.Data.Batch.BatchID)
		require.NotZero(t, payload.Data.Batch.BatchCreatedAt)
		return payload.Data.Batch
	}

	first := importBatch("first import", "one@example.com----pw1----client1----tok1\ntwo@example.com----pw2----client2----tok2")
	second := importBatch("second import", "three@example.com----pw3----client3----tok3")
	require.NotEqual(t, first.BatchID, second.BatchID)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/emails?type=microsoft", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var listed struct {
		Data struct {
			Items   []EmailRecord `json:"items"`
			Total   int           `json:"total"`
			Batches []EmailBatch  `json:"batches"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &listed))
	require.Equal(t, 3, listed.Data.Total)
	require.Len(t, listed.Data.Items, 3)
	require.Len(t, listed.Data.Batches, 2)
	for _, item := range listed.Data.Items {
		require.NotEmpty(t, item.BatchID)
		require.NotEmpty(t, item.BatchName)
		require.NotZero(t, item.BatchCreatedAt)
	}

	// Type-scoped deletion removes only the requested batch records.
	w = httptest.NewRecorder()
	path := "/emails/batches/" + first.BatchID + "?type=microsoft"
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, path, nil))
	require.Equal(t, http.StatusOK, w.Code)
	var deleted struct {
		Data struct {
			Deleted int `json:"deleted"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &deleted))
	require.Equal(t, 2, deleted.Data.Deleted)

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/emails?type=microsoft", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &listed))
	require.Equal(t, 1, listed.Data.Total)
	require.Len(t, listed.Data.Batches, 1)
	require.Equal(t, second.BatchID, listed.Data.Batches[0].BatchID)

	// Global deletion works without a type query.
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/emails/batches/"+second.BatchID, nil))
	require.Equal(t, http.StatusOK, w.Code)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/emails", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &listed))
	require.Equal(t, 0, listed.Data.Total)
	require.Empty(t, listed.Data.Batches)
}

func TestEmailManagementLegacyRecordsReceiveSyntheticBatch(t *testing.T) {
	settings := &emailManagementSettingsStub{}
	legacy := emailManagementState{
		Version: 1,
		NextID:  2,
		Items:   []EmailRecord{{ID: 1, Type: emailTypeICloud, Email: "legacy@icloud.com", CreatedAt: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)}},
	}
	raw, err := json.Marshal(legacy)
	require.NoError(t, err)
	settings.v = string(raw)
	h := NewEmailManagementHandler(settings)
	r := emailManagementRouter(h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/emails?type=icloud", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var listed struct {
		Data struct {
			Items   []EmailRecord `json:"items"`
			Batches []EmailBatch  `json:"batches"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &listed))
	require.Len(t, listed.Data.Items, 1)
	require.Equal(t, "legacy-icloud", listed.Data.Items[0].BatchID)
	require.Equal(t, legacyEmailBatchName, listed.Data.Items[0].BatchName)
	require.Len(t, listed.Data.Batches, 1)
	require.Equal(t, "legacy-icloud", listed.Data.Batches[0].BatchID)

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/emails/batches/legacy-icloud?type=icloud", nil))
	require.Equal(t, http.StatusOK, w.Code)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/emails?type=icloud", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &listed))
	require.Empty(t, listed.Data.Items)
	require.Empty(t, listed.Data.Batches)
}

func TestEmailManagementDeleteBatchCanScopeTypeOrDeleteGlobally(t *testing.T) {
	settings := &emailManagementSettingsStub{}
	createdAt := time.Date(2026, 8, 2, 0, 0, 0, 0, time.UTC)
	state := emailManagementState{
		Version: 1,
		NextID:  3,
		Items: []EmailRecord{
			{ID: 1, Type: emailTypeMicrosoft, Email: "shared-ms@example.com", BatchID: "shared-batch", BatchName: "shared", BatchCreatedAt: createdAt},
			{ID: 2, Type: emailTypeICloud, Email: "shared-icloud@example.com", BatchID: "shared-batch", BatchName: "shared", BatchCreatedAt: createdAt},
		},
	}
	raw, err := json.Marshal(state)
	require.NoError(t, err)
	settings.v = string(raw)
	h := NewEmailManagementHandler(settings)
	r := emailManagementRouter(h)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/emails/batches/shared-batch?type=microsoft", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var result struct {
		Data struct {
			Deleted int `json:"deleted"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	require.Equal(t, 1, result.Data.Deleted)

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/emails", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var listed struct {
		Data struct {
			Items []EmailRecord `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &listed))
	require.Len(t, listed.Data.Items, 1)
	require.Equal(t, emailTypeICloud, listed.Data.Items[0].Type)

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/emails/batches/shared-batch", nil))
	require.Equal(t, http.StatusOK, w.Code)
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &result))
	require.Equal(t, 1, result.Data.Deleted)
}

func TestEmailManagementDeleteBatchQueryCompatibility(t *testing.T) {
	settings := &emailManagementSettingsStub{}
	state := emailManagementState{
		Version: 1,
		NextID:  2,
		Items:   []EmailRecord{{ID: 1, Type: emailTypeAC, Code: "FREE-QUERY-BATCH-CODE", BatchID: "query-batch", BatchName: "query"}},
	}
	raw, err := json.Marshal(state)
	require.NoError(t, err)
	settings.v = string(raw)
	h := NewEmailManagementHandler(settings)
	r := emailManagementRouter(h)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/emails?batch_id=query-batch&type=ac", nil))
	require.Equal(t, http.StatusOK, w.Code)
	var payload struct {
		Data struct {
			Deleted int `json:"deleted"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &payload))
	require.Equal(t, 1, payload.Data.Deleted)
}
