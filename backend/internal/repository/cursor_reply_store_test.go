package repository

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func cursorReplyCache(t *testing.T, server *miniredis.Miniredis) *gatewayCache {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return NewGatewayCache(rdb).(*gatewayCache)
}

func TestCursorReplyElectionAndExpiry(t *testing.T) {
	server := miniredis.RunT(t)
	stores := []*gatewayCache{cursorReplyCache(t, server), cursorReplyCache(t, server)}
	ctx := t.Context()
	const id = "batch"
	require.NoError(t, stores[0].SaveCursorRound(ctx, id, "original", time.Hour))
	var replies [16]string
	var wg sync.WaitGroup
	for i := range replies {
		wg.Go(func() {
			got, err := stores[i%2].BeginCursorReply(ctx, id, fmt.Sprintf("pending:writer-%d", i), time.Minute)
			if err != nil {
				t.Errorf("begin: %v", err)
			}
			replies[i] = got
		})
	}
	wg.Wait()
	key := cursorReplyPrefix + id
	winner, err := server.Get(key)
	require.NoError(t, err)
	for i, got := range replies {
		if winner == fmt.Sprintf("pending:writer-%d", i) {
			require.Empty(t, got)
		} else {
			require.Equal(t, winner, got)
		}
	}
	require.Equal(t, time.Minute, server.TTL(key))
	server.FastForward(time.Second)
	got, err := stores[1].BeginCursorReply(ctx, id, "pending:observer", time.Hour)
	require.NoError(t, err)
	require.Equal(t, winner, got)
	require.Equal(t, 59*time.Second, server.TTL(key))
	for _, value := range []string{"", "wrong"} {
		ok, err := stores[1].FinishCursorReply(ctx, id, "pending:other", value, time.Hour)
		require.NoError(t, err)
		require.False(t, ok)
	}
	ok, err := stores[0].FinishCursorReply(ctx, id, winner, "sealed:reply", 3*time.Second)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = stores[0].FinishCursorReply(ctx, id, winner, "", 0)
	require.NoError(t, err)
	require.False(t, ok)
	got, err = stores[1].BeginCursorReply(ctx, id, "pending:reader", time.Hour)
	require.NoError(t, err)
	require.Equal(t, "sealed:reply", got)
	require.Equal(t, 3*time.Second, server.TTL(key))
	server.FastForward(3 * time.Second)
	require.False(t, server.Exists(key))
	got, err = stores[0].LoadCursorRound(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "original", got)
}

func TestCursorReplyReleaseAndLateWriter(t *testing.T) {
	server := miniredis.RunT(t)
	store := cursorReplyCache(t, server)
	ctx := t.Context()
	const id, old, next = "batch", "pending:old", "pending:new"
	for _, owner := range []string{"", "pending:", "pending: ", "pending:a:b", "sealed:reply"} {
		_, err := store.BeginCursorReply(ctx, id, owner, time.Minute)
		require.Error(t, err)
		_, err = store.FinishCursorReply(ctx, id, owner, "", 0)
		require.Error(t, err)
	}
	_, err := store.BeginCursorReply(ctx, id, old, 0)
	require.Error(t, err)
	got, err := store.BeginCursorReply(ctx, id, old, time.Second)
	require.NoError(t, err)
	require.Empty(t, got)
	server.FastForward(time.Second)
	ok, err := store.FinishCursorReply(ctx, id, old, "late", time.Minute)
	require.NoError(t, err)
	require.False(t, ok)
	got, err = store.BeginCursorReply(ctx, id, next, time.Minute)
	require.NoError(t, err)
	require.Empty(t, got)
	for _, value := range []string{"late", ""} {
		ok, err = store.FinishCursorReply(ctx, id, old, value, time.Hour)
		require.NoError(t, err)
		require.False(t, ok)
	}
	_, err = store.FinishCursorReply(ctx, id, next, "terminal", 0)
	require.Error(t, err)
	_, err = store.FinishCursorReply(ctx, id, next, old, time.Hour)
	require.Error(t, err)
	require.Equal(t, time.Minute, server.TTL(cursorReplyPrefix+id))
	ok, err = store.FinishCursorReply(ctx, id, next, "", 0)
	require.NoError(t, err)
	require.True(t, ok)
	require.False(t, server.Exists(cursorReplyPrefix+id))
}
