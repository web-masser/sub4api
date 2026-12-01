package admin

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestAccountResponseCodexTicketsUsesConfiguredPolicy(t *testing.T) {
	h := &AccountHandler{cfg: &config.Config{}}
	models, err := service.ModelTraceTicketModels()
	require.NoError(t, err)
	modelParticipation := make(map[string]bool, len(models))
	for _, model := range models {
		modelParticipation[model] = true
	}
	account := &service.Account{
		ID: 41, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth, Status: service.StatusActive,
		Extra: map[string]any{
			"codex_ticket_harvest_enabled": true,
			"codex_ticket_harvest_models":  modelParticipation,
		},
	}
	initial := h.accountResponseFromService(account).CodexTurnTickets
	require.Len(t, initial, len(models))
	for _, ticket := range initial {
		require.False(t, ticket.HarvestEnabled)
	}
	h.cfg.Gateway.OpenAICodexTicket = config.OpenAICodexTicketConfig{Enabled: true, Models: models, FailClosed: false}
	status := h.accountListResponseFromService(account).CodexTurnTickets
	require.Len(t, status, len(models))
	require.Equal(t, models[0], status[0].Model)
	require.True(t, status[0].HarvestEnabled)
	require.False(t, status[0].Blocked)
	h.cfg.Gateway.OpenAICodexTicket.FailClosed = true
	require.True(t, h.accountResponseFromService(account).CodexTurnTickets[0].Blocked)
}

func TestCodexFingerprintVersionIncludesSharedModel(t *testing.T) {
	writer := httptest.NewRecorder()
	client, _ := gin.CreateTestContext(writer)
	(&AccountHandler{}).GetCodexFingerprintVersion(client)
	var models []string
	for _, model := range gjson.GetBytes(writer.Body.Bytes(), "data.models").Array() {
		models = append(models, model.String())
	}
	require.Equal(t, 200, writer.Code)
	require.Contains(t, models, "gpt-6.1-sol")
	require.Contains(t, models, "gpt-6-astra")
}

func TestCodexFingerprintRefreshErrorsAreActionable(t *testing.T) {
	tests := []struct {
		name    string
		err     error
		status  int
		reason  string
		message string
	}{
		{
			name:    "source unavailable",
			err:     errors.Join(service.ErrModelTraceFingerprintSourceUnavailable, errors.New("connection refused")),
			status:  http.StatusServiceUnavailable,
			reason:  "CODEX_FINGERPRINT_SOURCE_UNAVAILABLE",
			message: "Fingerprint source is unavailable; the current version was kept",
		},
		{
			name:    "source format incompatible",
			err:     errors.Join(service.ErrModelTraceFingerprintSourceIncompatible, errors.New("unrecognized schema")),
			status:  http.StatusBadGateway,
			reason:  "CODEX_FINGERPRINT_SOURCE_INCOMPATIBLE",
			message: "Fingerprint source format is not supported by this server; the current version was kept",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			writer := httptest.NewRecorder()
			client, _ := gin.CreateTestContext(writer)
			codexFingerprintRefreshError(client, test.err)
			require.Equal(t, test.status, writer.Code)
			require.Equal(t, test.reason, gjson.GetBytes(writer.Body.Bytes(), "reason").String())
			require.Equal(t, test.message, gjson.GetBytes(writer.Body.Bytes(), "message").String())
		})
	}
}

func TestAccountResponseCodexTicketsReadsLiveSettingsAfterRestart(t *testing.T) {
	cfg := &config.Config{}
	repo := &settingHandlerRepoStub{values: map[string]string{service.SettingKeyOpenAICodexTicketEnabled: "true"}}
	settings := service.NewSettingService(repo, cfg)
	h := &AccountHandler{cfg: cfg}
	h.SetCodexTicketSettings(settings)
	models, err := service.ModelTraceTicketModels()
	require.NoError(t, err)
	modelParticipation := make(map[string]bool, len(models))
	for _, model := range models {
		modelParticipation[model] = true
	}
	account := &service.Account{
		ID: 41, Platform: service.PlatformOpenAI, Type: service.AccountTypeSetupToken, Status: service.StatusActive,
		Extra: map[string]any{
			"codex_ticket_harvest_enabled": true,
			"codex_ticket_harvest_models":  modelParticipation,
		},
	}
	status := h.accountListResponseFromService(account).CodexTurnTickets
	require.Len(t, status, len(models))
	require.True(t, status[0].HarvestEnabled)
	require.False(t, cfg.Gateway.OpenAICodexTicket.Enabled)
	repo.values[service.SettingKeyOpenAICodexTicketEnabled] = "false"
	settings.InvalidateOpenAICodexTicketEnabledCache()
	status = h.accountResponseFromService(account).CodexTurnTickets
	require.Len(t, status, len(models))
	require.False(t, status[0].HarvestEnabled)
}
