package service

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/stretchr/testify/require"
)

func TestArchivedTicketIsMetadataOnly(t *testing.T) {
	account := ticketTestAccount(41)
	account.Extra = map[string]any{
		"codex_allow_without_ticket": false, "codex_ticket_harvest_enabled": true,
		"codex_turn_ticket:gpt-6-astra": map[string]any{
			"generation_id": "archived", "state": "fixture-state", "cookie": "fixture-cookie",
			"captured_at": "2026-01-02T03:04:05Z",
		},
	}
	cfg := &config.Config{}
	cfg.Gateway.OpenAICodexTicket.Enabled = true
	cfg.Gateway.OpenAICodexTicket.FailClosed = true
	svc := &OpenAIGatewayService{cfg: cfg}
	require.False(t, svc.openAICodexTicketBlocksAccount(account, "gpt-6-astra"))
	headers := http.Header{}
	require.NoError(t, svc.applyOpenAICodexTicket(t.Context(), account, "gpt-6-astra", headers))
	require.Empty(t, headers)
	secret, err := svc.GetCodexTicketInvalidation(t.Context(), account.ID, 1)
	require.Nil(t, secret)
	require.ErrorIs(t, err, ErrCodexTicketHistoryReadOnly)
	statuses := OpenAICodexTicketStatuses(account, cfg.Gateway.OpenAICodexTicket, time.Now())
	for _, status := range statuses {
		if status.Model != "gpt-6-astra" {
			continue
		}
		require.True(t, status.Recorded)
		require.NotNil(t, status.CapturedAt)
		require.False(t, status.Ready)
		require.False(t, status.Blocked)
		encoded, err := json.Marshal(status)
		require.NoError(t, err)
		require.NotContains(t, string(encoded), "fixture-state")
		require.NotContains(t, string(encoded), "fixture-cookie")
		return
	}
	t.Fatal("archive summary missing")
}

func TestModelTraceReleaseGatewayScope(t *testing.T) {
	for _, kind := range []string{AccountTypeAPIKey, AccountTypeOAuth} {
		account := &Account{Platform: PlatformOpenAI, Type: kind, Status: StatusActive, Schedulable: true}
		require.True(t, account.IsSchedulable(), kind)
		account.Schedulable = false
		require.False(t, account.IsSchedulable(), kind)
	}
	cfg := &config.Config{}
	cfg.Gateway.OpenAICodexTicket.Enabled = true
	require.False(t, (&OpenAIGatewayService{cfg: cfg}).openAICodexTicketEnabled())
	_, err := (&OpenAIGatewayService{}).ManualCodexTicketHarvest(t.Context(), 1, "gpt-6-astra")
	require.ErrorIs(t, err, ErrCodexTicketBuildDisabled)
	require.False(t, CodexTicketHarvestSupportedByBuild())
	statuses := OpenAICodexTicketStatuses(ticketTestAccount(41), config.OpenAICodexTicketConfig{Enabled: true}, time.Now())
	for _, status := range statuses {
		if status.Model == "gpt-6-astra" {
			require.False(t, status.HarvestBuildSupported)
			require.False(t, status.HarvestEnabled)
			return
		}
	}
	t.Fatal("expected gpt-6-astra ticket status")
}
