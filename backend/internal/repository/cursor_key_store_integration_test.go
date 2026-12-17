//go:build integration

package repository

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/cursorkeys"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestCursorKeyPostgresAdmissionAcrossReplicas(t *testing.T) {
	ctx := context.Background()
	replicas := []*accountRepository{{sql: integrationDB}, {sql: integrationDB}}
	keys := []cursorkeys.Config{{Key: uuid.NewString(), RequestsPerMinute: 100, MaxConcurrency: 3}}
	var wg sync.WaitGroup
	leases := make(chan *cursorkeys.Lease, 32)
	for i := range 32 {
		wg.Go(func() {
			lease, _, err := cursorkeys.Acquire(ctx, replicas[i%2], 1, keys, time.Minute)
			if err == nil {
				leases <- lease
			} else if !errors.Is(err, cursorkeys.ErrBusy) {
				t.Errorf("admission: %v", err)
			}
		})
	}
	wg.Wait()
	close(leases)
	require.Len(t, leases, 3)
	for lease := range leases {
		require.NoError(t, lease.Finish(ctx, true, 0))
	}
	third := &accountRepository{sql: integrationDB}
	_, _, err := cursorkeys.Acquire(ctx, third, 2, keys, time.Minute)
	require.ErrorIs(t, err, cursorkeys.ErrExhausted)
	id := keys[0].ID()
	windows, now, err := third.ReadCursorKeys(ctx, []string{id})
	require.NoError(t, err)
	status := keys[0].StatusAt(windows[id], now)
	require.Equal(t, "disabled", status.State)
	require.Equal(t, 3, status.RequestsLastMin)
	require.Zero(t, status.ActiveConcurrency)
	require.Equal(t, 3, keys[0].AccountStatusAt(windows[id], now, 1).RequestsLastMin)
	other := keys[0].AccountStatusAt(windows[id], now, 2)
	require.Zero(t, other.RequestsLastMin)
	require.Equal(t, "disabled", other.State)
}
