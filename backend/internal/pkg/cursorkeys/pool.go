// Package cursorkeys schedules gateway requests, not Cursor billing units.
package cursorkeys

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/rand/v2"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	DefaultRPM         = 100
	DefaultConcurrency = 3
	MaxKeys            = 64
)

// Config contains a secret. Never embed it in a list, runtime status or log.
type Config struct {
	Key               string `json:"key"`
	RequestsPerMinute int    `json:"requests_per_minute"`
	MaxConcurrency    int    `json:"max_concurrency"`
}

func (c Config) ID() string {
	digest := sha256.Sum256([]byte(c.Key))
	return hex.EncodeToString(digest[:])
}

type Status struct {
	Counts
	MaskedKey         string     `json:"masked_key"`
	MaxConcurrency    int        `json:"max_concurrency"`
	RequestsPerMinute int        `json:"requests_per_minute"`
	KeyTotals         *Counts    `json:"key_totals,omitempty"` // when other accounts or pre-upgrade requests also use this credential
	RemainingQuota    *int       `json:"remaining_quota"`      // nil: not reported; zero only after confirmed exhaustion
	State             string     `json:"state"`
	CooldownUntil     *time.Time `json:"cooldown_until,omitempty"`
}

type Counts struct {
	ActiveConcurrency int `json:"active_concurrency"`
	RequestsLastMin   int `json:"requests_last_minute"`
}

// Window is stored under a fingerprint, never an account ID or plaintext key.
// Request starts and lease expirations use Unix milliseconds from the store.
type Window struct {
	Starts        []int64           `json:"starts,omitempty"` // credential-wide admission barrier, including legacy requests
	AccountStarts map[int64][]int64 `json:"account_starts,omitempty"`
	Leases        map[string]int64  `json:"leases,omitempty"` // new lease IDs are prefixed with the owning account
	BlockedTo     int64             `json:"blocked_to,omitempty"`
	Exhausted     bool              `json:"exhausted,omitempty"`
}

type Store interface {
	// Update serializes read/modify/write for this key on every gateway replica.
	// A false return from edit leaves the persisted state unchanged.
	UpdateCursorKey(context.Context, string, func(*Window, time.Time) bool) error
	ReadCursorKeys(context.Context, []string) (map[string]Window, time.Time, error)
}

func recentStarts(starts []int64, now time.Time) []int64 {
	cutoff := now.Add(-time.Minute).UnixMilli()
	for len(starts) > 0 && starts[0] <= cutoff {
		starts = starts[1:]
	}
	return starts
}

func (w *Window) prune(now time.Time) {
	w.Starts = recentStarts(w.Starts, now)
	for account, starts := range w.AccountStarts {
		if live := recentStarts(starts, now); len(live) != 0 {
			w.AccountStarts[account] = live
		} else {
			delete(w.AccountStarts, account)
		}
	}
	for id, until := range w.Leases {
		if until <= now.UnixMilli() {
			delete(w.Leases, id)
		}
	}
}

func accountPrefix(id int64) string { return strconv.FormatInt(id, 10) + ":" }

func (w Window) counts(starts []int64, leasePrefix string, now time.Time) Counts {
	c := Counts{RequestsLastMin: len(recentStarts(starts, now))}
	for token, until := range w.Leases {
		if until > now.UnixMilli() && strings.HasPrefix(token, leasePrefix) {
			c.ActiveConcurrency++
		}
	}
	return c
}

// StatusAt also handles a recently lowered RPM limit: several starts may
// have to expire before another request can be admitted.
func (c Config) StatusAt(w Window, now time.Time) Status {
	// Read snapshots may be shared by several accounts using the same key.
	runes := []rune(c.Key)
	mask := "••••"
	if len(runes) > 8 {
		mask += string(runes[len(runes)-4:])
	}
	s := Status{MaskedKey: mask, MaxConcurrency: c.MaxConcurrency, RequestsPerMinute: c.RequestsPerMinute, State: "ready"}
	s.Counts = w.counts(w.Starts, "", now)
	until := w.BlockedTo
	if s.RequestsLastMin >= c.RequestsPerMinute {
		until = max(until, w.Starts[len(w.Starts)-c.RequestsPerMinute]+time.Minute.Milliseconds())
	}
	switch {
	case w.Exhausted:
		s.State = "disabled"
		s.RemainingQuota = new(int)
	case until > now.UnixMilli():
		s.State = "cooling"
		t := time.UnixMilli(until).UTC()
		s.CooldownUntil = &t
	case s.ActiveConcurrency >= c.MaxConcurrency:
		s.State = "busy"
	}
	return s
}

// AccountStatusAt reports work actually routed through this row, but a copied
// credential cannot evade its existing rate, concurrency or exhaustion guard.
// Legacy starts and lease IDs have no known owner; never assign them to every row.
func (c Config) AccountStatusAt(w Window, now time.Time, accountID int64) Status {
	s := c.StatusAt(w, now)
	local := w.counts(w.AccountStarts[accountID], accountPrefix(accountID), now)
	if total := s.Counts; total != local {
		s.KeyTotals = &total
		s.Counts = local
	}
	return s
}

var (
	ErrBusy      = errors.New("no Cursor key has a free request slot")
	ErrExhausted = errors.New("all eligible Cursor keys have exhausted their quota")
)

type Lease struct {
	Key       string
	store     Store
	token     string
	keyHash   string
	accountID int64
	rpm       int
}

// Zero means that this key cannot become available just by waiting.
func (s Status) retryDelay(now time.Time) time.Duration {
	switch s.State {
	case "busy":
		return time.Second
	case "cooling":
		return s.CooldownUntil.Sub(now)
	}
	return 0
}

// Acquire tries keys in random order and commits the RPM start and in-flight
// slot together, before any upstream call. Rejected attempts consume neither.
func Acquire(ctx context.Context, store Store, accountID int64, keys []Config, lifetime time.Duration) (*Lease, time.Duration, error) {
	token := accountPrefix(accountID) + uuid.NewString()
	var wait time.Duration
	for _, i := range rand.Perm(len(keys)) {
		c := keys[i]
		id := c.ID()
		var acquired bool
		err := store.UpdateCursorKey(ctx, id, func(w *Window, now time.Time) bool {
			w.prune(now)
			status := c.StatusAt(*w, now)
			switch status.State {
			case "ready":
				if w.Leases == nil {
					w.Leases = make(map[string]int64)
				}
				w.Leases[token] = now.Add(lifetime).UnixMilli()
				w.Starts = append(w.Starts, now.UnixMilli())
				if w.AccountStarts == nil {
					w.AccountStarts = make(map[int64][]int64)
				}
				w.AccountStarts[accountID] = append(w.AccountStarts[accountID], now.UnixMilli())
				acquired = true
			case "busy", "cooling":
				delay := status.retryDelay(now)
				if wait == 0 || delay < wait {
					wait = delay
				}
			}
			return acquired
		})
		if err != nil {
			return nil, 0, err
		}
		if acquired {
			return &Lease{Key: c.Key, keyHash: id, store: store, token: token, accountID: accountID, rpm: c.RequestsPerMinute}, 0, nil
		}
	}
	if wait != 0 {
		return nil, wait, ErrBusy
	}
	return nil, 0, ErrExhausted
}

// AcquireWithWait absorbs brief bursts before any upstream work. While full,
// poll a single read-only snapshot per interval, not a row-lock transaction
// per credential. Only Acquire may actually admit a request.
func AcquireWithWait(ctx context.Context, store Store, accountID int64, keys []Config, lifetime, budget time.Duration) (*Lease, time.Duration, error) {
	deadline := time.Now().Add(budget)
	lease, retry, err := Acquire(ctx, store, accountID, keys, lifetime)
	if !errors.Is(err, ErrBusy) || retry > time.Until(deadline) {
		return lease, retry, err
	}
	ids := make([]string, len(keys))
	for i := range keys {
		ids[i] = keys[i].ID()
	}
	interval := 200 * time.Millisecond
	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, retry, ErrBusy
		}
		delay := min(retry, remaining, interval+rand.N(100*time.Millisecond))
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, 0, ctx.Err()
		case <-timer.C:
		}
		interval = min(2*interval, time.Second)
		windows, now, err := store.ReadCursorKeys(ctx, ids)
		if err != nil {
			return nil, 0, err
		}
		retry = 0
		var candidates []Config
		for i, cfg := range keys {
			status := cfg.StatusAt(windows[ids[i]], now)
			if status.State == "ready" {
				candidates = append(candidates, cfg)
			}
			wait := status.retryDelay(now)
			if wait > 0 && (retry == 0 || wait < retry) {
				retry = wait
			}
		}
		if len(candidates) > 0 {
			// Snapshot state is advisory; another replica can win the slot.
			got, wait, acquireErr := Acquire(ctx, store, accountID, candidates, lifetime)
			if !errors.Is(acquireErr, ErrBusy) && !errors.Is(acquireErr, ErrExhausted) {
				return got, wait, acquireErr
			}
			if wait > 0 && (retry == 0 || wait < retry) {
				retry = wait
			}
		}
		if retry == 0 {
			return nil, 0, ErrExhausted
		}
		if retry > time.Second && retry > time.Until(deadline) {
			return nil, retry, ErrBusy
		}
	}
}

// AdmitRetry accounts for a second sequential Send under the original slot.
// Do not acquire another slot, extend the lease or wait for limits to clear.
func (l *Lease) AdmitRetry(ctx context.Context) error {
	admission := ErrBusy
	err := l.store.UpdateCursorKey(ctx, l.keyHash, func(w *Window, now time.Time) bool {
		w.prune(now)
		if w.Exhausted {
			admission = ErrExhausted
			return false
		}
		if _, ok := w.Leases[l.token]; !ok || w.BlockedTo > now.UnixMilli() || len(w.Starts) >= l.rpm {
			return false
		}
		w.Starts = append(w.Starts, now.UnixMilli())
		if w.AccountStarts == nil {
			w.AccountStarts = make(map[int64][]int64)
		}
		w.AccountStarts[l.accountID] = append(w.AccountStarts[l.accountID], now.UnixMilli())
		admission = nil
		return true
	})
	if err != nil {
		return err
	}
	return admission
}

// Finish combines release and provider feedback into a single transaction.
// Concurrent successful requests cannot clear a newer block or exhaustion.
func (l *Lease) Finish(ctx context.Context, exhausted bool, backoff time.Duration) error {
	return l.update(ctx, true, exhausted, backoff)
}

// Block new admissions immediately, without releasing the current request's
// slot while it is still settling usage or writing its response.
func (l *Lease) Block(ctx context.Context, exhausted bool, backoff time.Duration) error {
	return l.update(ctx, false, exhausted, backoff)
}

func (l *Lease) update(ctx context.Context, release, exhausted bool, backoff time.Duration) error {
	return l.store.UpdateCursorKey(ctx, l.keyHash, func(w *Window, now time.Time) bool {
		w.prune(now)
		if release {
			delete(w.Leases, l.token)
		}
		w.Exhausted = w.Exhausted || exhausted
		if backoff > 0 {
			w.BlockedTo = max(w.BlockedTo, now.Add(backoff).UnixMilli())
		}
		return true
	})
}

// Cursor uses this value as the username in Basic Auth.
func ValidKey(s string) bool {
	return len(s) <= 4096 && strings.TrimSpace(s) != "" && !strings.ContainsAny(s, ":\r\n")
}
