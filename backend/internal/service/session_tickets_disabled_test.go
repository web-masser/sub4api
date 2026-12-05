//go:build no_session_tickets

package service

import (
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/config"
	"github.com/stretchr/testify/require"
)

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
