package repository

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorincluded"
	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestCursorRoundAcrossGatewayInstances(t *testing.T) {
	server := miniredis.RunT(t)
	connect := func() cursorincluded.RoundStore {
		rdb := redis.NewClient(&redis.Options{Addr: server.Addr()})
		t.Cleanup(func() { _ = rdb.Close() })
		return NewGatewayCache(rdb).(cursorincluded.RoundStore)
	}
	ctx := t.Context()
	a, b := connect(), connect()
	const ttl = 9 * time.Minute
	require.NoError(t, a.SaveCursorRound(ctx, "batch", "original", ttl))
	require.Error(t, b.SaveCursorRound(ctx, "batch", "other", ttl))
	won, err := b.ClaimCursorRound(ctx, "batch", "other", "owner")
	require.NoError(t, err)
	require.False(t, won)
	got, err := b.LoadCursorRound(ctx, "batch")
	require.NoError(t, err)
	require.Equal(t, "original", got)

	server.FastForward(time.Minute)
	var winners atomic.Int32
	var wg sync.WaitGroup
	for i := range 16 {
		store := []cursorincluded.RoundStore{a, b}[i%2]
		wg.Go(func() {
			ok, err := store.ClaimCursorRound(ctx, "batch", got, "owner")
			if err != nil {
				t.Errorf("claim: %v", err)
			}
			if ok {
				winners.Add(1)
			}
		})
	}
	wg.Wait()
	require.EqualValues(t, 1, winners.Load())
	got, err = b.LoadCursorRound(ctx, "batch")
	require.ErrorIs(t, err, cursorincluded.ErrRoundClaimed)
	require.Empty(t, got)
	won, err = a.ClaimCursorRound(ctx, "batch", cursorRoundClaimed, "owner")
	require.NoError(t, err)
	require.False(t, won)
	require.Equal(t, cursorReceiptTTL, server.TTL(cursorRoundPrefix+"batch"))
	server.FastForward(ttl - time.Minute)
	won, err = b.ClaimCursorRound(ctx, "batch", "", "owner")
	require.NoError(t, err)
	require.False(t, won)
	server.FastForward(cursorReceiptTTL)
	require.Empty(t, server.Keys())

	require.NoError(t, a.SaveCursorRound(ctx, "expires", "original", ttl))
	server.FastForward(ttl)
	got, err = b.LoadCursorRound(ctx, "expires")
	require.NoError(t, err)
	require.Empty(t, got)
	won, err = b.ClaimCursorRound(ctx, "expires", "original", "owner")
	require.NoError(t, err)
	require.False(t, won)
}

func TestCursorHistoryClaimsAndTimeoutTransition(t *testing.T) {
	server := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	store := NewGatewayCache(rdb).(cursorincluded.RoundStore)
	ctx := t.Context()
	const id = "live"
	require.NoError(t, store.SaveCursorRound(ctx, id, "original", 9*time.Minute))
	won, err := store.ClaimCursorRound(ctx, id, "", "owner")
	require.NoError(t, err)
	require.False(t, won)
	won, err = store.ClaimCursorRound(ctx, id, "original", "first")
	require.NoError(t, err)
	require.True(t, won)
	ok, err := store.AllowCursorHistoryRetry(ctx, id, "wrong", "history-only")
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = store.AllowCursorHistoryRetry(ctx, id, "first", "history-only")
	require.NoError(t, err)
	require.True(t, ok)
	for _, batch := range []struct{ id, value string }{{id, "history-only"}, {"missing", ""}} {
		var winners atomic.Int32
		var wg sync.WaitGroup
		for range 16 {
			wg.Go(func() {
				won, err := store.ClaimCursorRound(ctx, batch.id, batch.value, "second")
				if err != nil {
					t.Error(err)
				}
				if won {
					winners.Add(1)
				}
			})
		}
		wg.Wait()
		require.EqualValues(t, 1, winners.Load())
		_, err := store.LoadCursorRound(ctx, batch.id)
		require.ErrorIs(t, err, cursorincluded.ErrRoundClaimed)
	}
	ok, err = store.AllowCursorHistoryRetry(ctx, id, "first", "history-only")
	require.NoError(t, err)
	require.False(t, ok, "a late failure cannot reopen a second time")
}

func TestCursorDetachedHistoryOwnedTransition(t *testing.T) {
	server := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	store := NewGatewayCache(rdb).(cursorincluded.RoundStore)
	ctx := t.Context()
	require.NoError(t, server.Set(cursorRoundPrefix+"legacy", "claimed"))
	_, err := store.LoadCursorRound(ctx, "legacy")
	require.ErrorIs(t, err, cursorincluded.ErrRoundClaimed)
	for _, owner := range []string{"", "new"} {
		ok, err := store.AllowCursorHistoryRetry(ctx, "legacy", owner, "retry")
		require.NoError(t, err)
		require.False(t, ok)
	}
	const id = "detached"
	claim := func(expected string) string {
		var wg sync.WaitGroup
		owners := make(chan string, 16)
		for i := range 16 {
			wg.Go(func() {
				owner := fmt.Sprintf("%s-attempt-%d", expected, i)
				won, err := store.ClaimCursorRound(ctx, id, expected, owner)
				if err != nil {
					t.Error(err)
				}
				if won {
					owners <- owner
				}
			})
		}
		wg.Wait()
		require.Len(t, owners, 1)
		require.Equal(t, cursorReceiptTTL, server.TTL(cursorRoundPrefix+id))
		return <-owners
	}
	first := claim("")
	ok, err := store.AllowCursorHistoryRetry(ctx, id, "other", "retry")
	require.NoError(t, err)
	require.False(t, ok)
	ok, err = store.AllowCursorHistoryRetry(ctx, id, first, "retry")
	require.NoError(t, err)
	require.True(t, ok)
	claim("retry")
	ok, err = store.AllowCursorHistoryRetry(ctx, id, first, "retry")
	require.NoError(t, err)
	require.False(t, ok)
	_, err = store.LoadCursorRound(ctx, id)
	require.ErrorIs(t, err, cursorincluded.ErrRoundClaimed)
}
