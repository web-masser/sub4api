package admin

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestAutoReauthConfigEnabledDefaultsToTrue(t *testing.T) {
	require.False(t, autoReauthConfigEnabled(nil))
	require.True(t, autoReauthConfigEnabled(&service.Account{}))
	require.True(t, autoReauthConfigEnabled(&service.Account{Extra: map[string]any{}}))
	require.False(t, autoReauthConfigEnabled(&service.Account{
		Extra: map[string]any{service.AutoReauthEnabledExtraKey: false},
	}))
	require.True(t, autoReauthConfigEnabled(&service.Account{
		Extra: map[string]any{service.AutoReauthEnabledExtraKey: true},
	}))
}

func TestAutoReauthConcurrencyLimit(t *testing.T) {
	const jobs = 12

	svc := &AutoReauthService{}
	var active atomic.Int32
	var peak atomic.Int32
	var wg sync.WaitGroup
	wg.Add(jobs)

	for i := 0; i < jobs; i++ {
		go func() {
			defer wg.Done()
			svc.runWithConcurrencyLimit(func() {
				current := active.Add(1)
				for {
					old := peak.Load()
					if current <= old || peak.CompareAndSwap(old, current) {
						break
					}
				}
				time.Sleep(10 * time.Millisecond)
				active.Add(-1)
			})
		}()
	}

	wg.Wait()
	require.LessOrEqual(t, peak.Load(), int32(5))
	require.Equal(t, int32(0), active.Load())
}

func TestAutoReauthLimiterHonorsConfiguredValueAboveDefault(t *testing.T) {
	const configured = 12

	var limiter autoReauthLimiter
	entered := make(chan struct{}, configured)
	releaseGate := make(chan struct{})
	var releaseOnce sync.Once
	releaseAll := func() {
		releaseOnce.Do(func() { close(releaseGate) })
	}
	defer releaseAll()

	var wg sync.WaitGroup
	wg.Add(configured)
	for range configured {
		go func() {
			defer wg.Done()
			release := limiter.acquire(func() int { return configured })
			defer release()
			entered <- struct{}{}
			<-releaseGate
		}()
	}

	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	for range configured {
		select {
		case <-entered:
		case <-deadline.C:
			t.Fatalf("configured concurrency %d was capped before all sessions could start", configured)
		}
	}

	releaseAll()
	wg.Wait()
}
