package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

type oldScoreRangeHook struct{}

func (oldScoreRangeHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (oldScoreRangeHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (oldScoreRangeHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "zrange" && len(cmd.Args()) > 4 && cmd.Args()[4] == "byscore" {
			return errors.New("ERR value is not an integer or out of range")
		}
		return next(ctx, cmd)
	}
}

func TestCleanupScoreRangeCompatibility(t *testing.T) {
	ctx := t.Context()
	db := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: db.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	client.AddHook(oldScoreRangeHook{})
	cache := NewConcurrencyCache(client, 15, 900)
	queue := NewUserMsgQueueCache(client)
	indexes := []string{accountActiveIndexKey, userActiveIndexKey, umqLockIndexKey}
	for _, key := range indexes {
		require.NoError(t, client.ZAdd(ctx, key, redis.Z{Score: 1, Member: "50"}, redis.Z{Score: 1e15, Member: "51"}).Err())
	}
	require.NoError(t, client.Set(ctx, umqLockKey(52), "alive", time.Minute).Err())
	require.NoError(t, client.ZAdd(ctx, umqLockIndexKey, redis.Z{Score: 2, Member: "52"}).Err())
	require.NoError(t, cache.CleanupExpiredAccountSlotKeys(ctx))
	_, err := queue.ReconcileExpiredLockCandidates(ctx, 1)
	require.NoError(t, err)
	require.Equal(t, float64(2), client.ZScore(ctx, umqLockIndexKey, "52").Val())
	_, err = queue.ReconcileExpiredLockCandidates(ctx, 1)
	require.NoError(t, err)
	require.Greater(t, client.ZScore(ctx, umqLockIndexKey, "52").Val(), float64(2))
	require.Equal(t, "alive", client.Get(ctx, umqLockKey(52)).Val())
	for _, key := range indexes {
		require.ErrorIs(t, client.ZScore(ctx, key, "50").Err(), redis.Nil)
		require.Equal(t, float64(1e15), client.ZScore(ctx, key, "51").Val())
	}
}
