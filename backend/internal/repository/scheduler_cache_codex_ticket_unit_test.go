//go:build unit

package repository

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestSchedulerCacheOmitsTicketsAndAcceptsLegacyProjections(t *testing.T) {
	ctx := context.Background()
	cache := newSchedulerCacheUnit(t)
	now := time.Now()
	cache.now = func() time.Time { return now }
	account := service.Account{
		ID: 991, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Extra: map[string]any{
			"codex_allow_without_ticket":   false,
			"codex_ticket_harvest_enabled": false,
			"codex_turn_ticket:gpt-5.6-sol": map[string]any{
				"generation_id": "generation", "verification_method": "modeltrace_v1",
				"fingerprint_commit": "commit", "state": "private-turn-state", "cookie": "private-cookie",
			},
			"codex_turn_ticket:gpt-6-astra": map[string]any{"state": "unverified"},
		},
	}
	bucket := service.SchedulerBucket{GroupID: 1, Platform: service.PlatformOpenAI, Mode: service.SchedulerModeSingle}
	token, err := cache.CaptureBucketWriteToken(ctx, bucket)
	require.NoError(t, err)
	require.NoError(t, cache.SetSnapshot(ctx, bucket, token, []service.Account{account}))
	snapshot, hit, err := cache.GetSnapshot(ctx, bucket)
	require.NoError(t, err)
	require.True(t, hit)
	require.Len(t, snapshot, 1)
	require.False(t, snapshot[0].SchedulerTicketProjection)
	require.NotContains(t, snapshot[0].Extra, service.CodexTicketReadyModelsExtraKey)
	require.NotContains(t, snapshot[0].Extra, "codex_allow_without_ticket")
	require.NotContains(t, snapshot[0].Extra, "codex_ticket_harvest_enabled")
	require.True(t, service.OpenAICodexAllowsWithoutTicket(snapshot[0], "gpt-6-astra", false))
	metadata, err := cache.rdb.Get(ctx, schedulerAccountMetaKey("991")).Result()
	require.NoError(t, err)
	require.NotContains(t, metadata, "private-turn-state")
	require.NotContains(t, metadata, "private-cookie")
	require.NotContains(t, metadata, "codex_turn_ticket:")
	full, err := cache.GetAccount(ctx, account.ID)
	require.NoError(t, err)
	require.NotNil(t, full)
	require.Contains(t, full.Extra, "codex_turn_ticket:gpt-5.6-sol")

	for _, extra := range []map[string]any{
		{"codex_allow_without_ticket": false},
		{"codex_allow_without_ticket": false, service.CodexTicketReadyModelsExtraKey: map[string]bool{"gpt-5.6-sol": true}},
		{"codex_allow_without_ticket": false, "codex_ticket_harvest_enabled": true, service.CodexTicketReadyModelsExtraKey: map[string]bool{}},
		{"codex_turn_ticket:old": "private", "unrelated": true},
	} {
		legacy := *snapshot[0]
		legacy.Extra = extra
		raw, err := json.Marshal(legacy)
		require.NoError(t, err)
		require.NoError(t, cache.rdb.Set(ctx, schedulerAccountMetaKey("991"), raw, 0).Err())
		// Legacy writers do not advance revisions; their data becomes visible by the age plus stale-grace limit.
		now = now.Add(schedulerSnapshotCacheMaxAge + schedulerSnapshotCacheStaleGrace)
		restored, hit, err := cache.GetSnapshot(ctx, bucket)
		require.NoError(t, err)
		require.True(t, hit)
		require.Len(t, restored, 1)
		require.NotContains(t, restored[0].Extra, service.CodexTicketReadyModelsExtraKey)
		require.NotContains(t, restored[0].Extra, "codex_turn_ticket:old")
	}

	delete(account.Extra, "codex_turn_ticket:gpt-5.6-sol")
	require.NoError(t, cache.SetAccount(ctx, &account))
	snapshot, hit, err = cache.GetSnapshot(ctx, bucket)
	require.NoError(t, err)
	require.True(t, hit)
	require.NotContains(t, snapshot[0].Extra, service.CodexTicketReadyModelsExtraKey)
}

func TestSchedulerCacheCodexParticipationDefaultAndUpdates(t *testing.T) {
	ctx := context.Background()
	cache := newSchedulerCacheUnit(t)
	account := service.Account{
		ID: 992, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
		Extra: map[string]any{"codex_allow_without_ticket": false},
	}
	bucket := service.SchedulerBucket{GroupID: 1, Platform: service.PlatformOpenAI, Mode: service.SchedulerModeSingle}
	token, err := cache.CaptureBucketWriteToken(ctx, bucket)
	require.NoError(t, err)
	require.NoError(t, cache.SetSnapshot(ctx, bucket, token, []service.Account{account}))
	snapshot, hit, err := cache.GetSnapshot(ctx, bucket)
	require.NoError(t, err)
	require.True(t, hit)
	require.Len(t, snapshot, 1)
	require.NotContains(t, snapshot[0].Extra, "codex_ticket_harvest_enabled")
	require.NotContains(t, snapshot[0].Extra, "codex_ticket_harvest_models")
	require.True(t, service.OpenAICodexAllowsWithoutTicket(snapshot[0], "gpt-6-astra", false))
	require.NotContains(t, account.Extra, "codex_ticket_harvest_enabled", "projection must not mutate source settings")

	for _, enabled := range []bool{false, true} {
		account.Extra["codex_ticket_harvest_enabled"] = enabled
		account.Extra["codex_ticket_harvest_models"] = map[string]bool{"gpt-6-astra": true}
		require.True(t, shouldEnqueueSchedulerOutboxForExtraUpdates(map[string]any{"codex_ticket_harvest_enabled": enabled}))
		require.NoError(t, cache.SetAccount(ctx, &account))
		snapshot, hit, err = cache.GetSnapshot(ctx, bucket)
		require.NoError(t, err)
		require.True(t, hit)
		require.Len(t, snapshot, 1)
		require.NotContains(t, snapshot[0].Extra, "codex_ticket_harvest_enabled")
		require.True(t, service.OpenAICodexAllowsWithoutTicket(snapshot[0], "gpt-6-astra", false))
	}
}

func TestSchedulerCacheIgnoresStoredModelParticipation(t *testing.T) {
	for _, models := range []any{
		map[string]bool{"gpt-6-astra": false, "gpt-5.6-sol": true},
		map[string]any{"gpt-6-astra": false, "gpt-5.6-sol": true, "legacy": "false"},
	} {
		ctx := context.Background()
		cache := newSchedulerCacheUnit(t)
		account := service.Account{ID: 993, Platform: service.PlatformOpenAI, Type: service.AccountTypeOAuth,
			Extra: map[string]any{
				"codex_allow_without_ticket":   false,
				"codex_ticket_harvest_enabled": true,
				"codex_ticket_harvest_models":  models,
			},
		}
		bucket := service.SchedulerBucket{GroupID: 1, Platform: service.PlatformOpenAI, Mode: service.SchedulerModeSingle}
		token, err := cache.CaptureBucketWriteToken(ctx, bucket)
		require.NoError(t, err)
		require.NoError(t, cache.SetSnapshot(ctx, bucket, token, []service.Account{account}))
		snapshot, hit, err := cache.GetSnapshot(ctx, bucket)
		require.NoError(t, err)
		require.True(t, hit)
		require.Len(t, snapshot, 1)
		require.NotContains(t, snapshot[0].Extra, "codex_ticket_harvest_models")
		require.True(t, service.OpenAICodexAllowsWithoutTicket(snapshot[0], "gpt-6-astra", false))
		require.True(t, service.OpenAICodexAllowsWithoutTicket(snapshot[0], "gpt-5.6-sol", false))
		require.True(t, service.OpenAICodexAllowsWithoutTicket(snapshot[0], "legacy", false))

		account.Extra["codex_ticket_harvest_models"] = map[string]bool{"gpt-6-astra": true, "gpt-5.6-sol": false}
		require.True(t, shouldEnqueueSchedulerOutboxForExtraUpdates(map[string]any{"codex_ticket_harvest_models": account.Extra["codex_ticket_harvest_models"]}))
		require.NoError(t, cache.SetAccount(ctx, &account))
		snapshot, hit, err = cache.GetSnapshot(ctx, bucket)
		require.NoError(t, err)
		require.True(t, hit)
		require.True(t, service.OpenAICodexAllowsWithoutTicket(snapshot[0], "gpt-6-astra", false))
		require.True(t, service.OpenAICodexAllowsWithoutTicket(snapshot[0], "gpt-5.6-sol", false))
		require.NotContains(t, snapshot[0].Extra, "codex_allow_without_ticket")
	}
}
