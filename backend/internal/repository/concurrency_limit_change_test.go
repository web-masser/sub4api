package repository

import (
	"context"
	"strconv"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

func TestRequestSlotsFollowChangedConcurrencyWithoutRestart(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cache := NewConcurrencyCache(client, 15, 900)
	for _, tc := range []struct {
		name    string
		acquire func(context.Context, int64, int, string) (bool, error)
		release func(context.Context, int64, string) error
	}{
		{"user", cache.AcquireUserSlot, cache.ReleaseUserSlot},
		{"account", cache.AcquireAccountSlot, cache.ReleaseAccountSlot},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			check := func(request, limit int, want bool) {
				t.Helper()
				acquired, err := tc.acquire(ctx, 1, limit, strconv.Itoa(request))
				require.NoError(t, err)
				require.Equal(t, want, acquired)
			}
			for i := 1; i <= 5; i++ {
				check(i, 5, true)
			}
			check(6, 5, false)
			// The first five slots stay occupied while the administrator raises the limit.
			for i := 6; i <= 8; i++ {
				check(i, 8, true)
			}
			check(9, 8, false)
			require.NoError(t, tc.release(ctx, 1, "1"))
			check(9, 8, true)
		})
	}
}
