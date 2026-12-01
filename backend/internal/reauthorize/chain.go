package reauthorize

// 微软邮箱取件轮询链（取件配置）。
//
// 移植自 codex 注册机：一次授权取件默认 60s，由多个取件方式按时长轮流分担
// （默认 Nerver 20s → 寻游 20s → Graph 20s）。单轮取满仍无验证码则整轮重复
// （超过 60s 重复一次）。顺序与每个方式的时长都可在 邮箱管理 → 取件配置 中调整。

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// ChainStep method ids (subset of pickupMethods used inside the rotation).
const (
	chainMethodNerver = "microsoft_nerver"
	chainMethodXunyou = "microsoft_xunyou"
	chainMethodGraph  = "microsoft_graph"
	chainMethodIMAP   = "microsoft_imap"
)

// PickupChainStep is one entry of the Microsoft mailbox pickup rotation
// (取件顺序 + 取件时长). DurationSec is how long this method owns the
// rotation window per round; Enabled allows disabling an entry.
type PickupChainStep struct {
	Method      string `json:"method"`
	DurationSec int    `json:"duration_sec"`
	Enabled     bool   `json:"enabled"`
}

// DefaultPickupChain returns the default rotation: Nerver 20s → 寻游 20s →
// Graph 20s (合计 60s)。Nerver 的 20s 窗口内同时查询 INBOX 与 Junk，
// 因此不会增加轮询链总时长。IMAP 作为可选项默认关闭，可在取件配置中启用。
func DefaultPickupChain() []PickupChainStep {
	return []PickupChainStep{
		{Method: chainMethodNerver, DurationSec: 20, Enabled: true},
		{Method: chainMethodXunyou, DurationSec: 20, Enabled: true},
		{Method: chainMethodGraph, DurationSec: 20, Enabled: true},
		{Method: chainMethodIMAP, DurationSec: 20, Enabled: false},
	}
}

const (
	defaultChainStepDurationSec = 20
	minChainStepDurationSec     = 5
	maxChainStepDurationSec     = 300
)

// NormalizePickupChain merges persisted steps with the known method registry:
// unknown ids are dropped, missing registry methods are appended (disabled),
// durations are clamped to [5,300] with 0 meaning the 20s default.
func NormalizePickupChain(persisted []PickupChainStep) []PickupChainStep {
	out := make([]PickupChainStep, 0, len(persisted)+4)
	seen := map[string]bool{}
	for _, step := range persisted {
		if PickupMethodByID(step.Method) == nil || seen[step.Method] {
			continue
		}
		d := step.DurationSec
		if d <= 0 {
			d = defaultChainStepDurationSec
		}
		if d < minChainStepDurationSec {
			d = minChainStepDurationSec
		}
		if d > maxChainStepDurationSec {
			d = maxChainStepDurationSec
		}
		out = append(out, PickupChainStep{Method: step.Method, DurationSec: d, Enabled: step.Enabled})
		seen[step.Method] = true
	}
	for _, step := range DefaultPickupChain() {
		if !seen[step.Method] && PickupMethodByID(step.Method) != nil {
			out = append(out, step)
		}
	}
	return out
}

// ChainRoundDurationSec sums every enabled step duration (default 60s).
func ChainRoundDurationSec(steps []PickupChainStep) int {
	total := 0
	for _, step := range steps {
		if step.Enabled {
			total += step.DurationSec
		}
	}
	return total
}

// ---------------------------------------------------------------------------
// ChainProvider — rotates through the configured providers over time
// ---------------------------------------------------------------------------

type chainEntry struct {
	step     PickupChainStep
	provider PickupProvider
	missing  []string
}

// ChainProvider implements PickupProvider by time-slicing across the enabled
// providers of the configured 取件顺序. Each FetchMails call maps the elapsed
// time to the owning provider of the current window and polls just that one,
// so the caller's existing OTP polling loop drives the rotation unchanged.
type ChainProvider struct {
	entries []chainEntry
	rounds  int // total rounds; 1 round = sum(enabled durations)
	round   time.Duration

	client *http.Client

	mu        sync.Mutex
	started   time.Time
	lastPoll  time.Time
	logged    bool
	skipped   map[string]bool
	pollGap   time.Duration
	timeNowFn func() time.Time // injectable clock (tests)
}

// NewChainProvider builds the rotation for the given info/proxy. rounds is the
// total number of rotations (1 = single pass). logf receives progress lines.
func NewChainProvider(cfg Config, info PickupInfo, proxy string, rounds int, logf func(string, ...any)) *ChainProvider {
	steps := NormalizePickupChain(cfg.MicrosoftPickupChain)
	if rounds < 1 {
		rounds = 1 + cfg.PickupRepeatRounds
	}
	if rounds < 1 {
		rounds = 1
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	c := &ChainProvider{rounds: rounds, client: &http.Client{Timeout: 20 * time.Second}, pollGap: 3 * time.Second, timeNowFn: time.Now}
	for _, step := range steps {
		if !step.Enabled {
			continue
		}
		missing := pickupMethodMissingCredentials(step.Method, info)
		entry := chainEntry{step: step, missing: missing}
		if len(missing) == 0 {
			if p, err := NewPickupProviderWithClient(step.Method, info, proxy, c.client); err == nil {
				entry.provider = p
			} else {
				entry.missing = []string{err.Error()}
			}
		}
		c.entries = append(c.entries, entry)
	}
	c.round = time.Duration(ChainRoundDurationSec(steps)) * time.Second
	if c.round <= 0 {
		c.round = 60 * time.Second
	}

	labels := make([]string, 0, len(c.entries))
	for _, e := range c.entries {
		label := e.step.Method
		if m := PickupMethodByID(e.step.Method); m != nil {
			label = m.Name
		}
		state := fmt.Sprintf("%s(%ds)", label, e.step.DurationSec)
		if e.provider == nil {
			state += "[缺少凭据跳过]"
		}
		labels = append(labels, state)
	}
	logf("[取件] 轮询链: %v，单轮 %ds，共 %d 轮", labels, int(c.round.Seconds()), c.rounds)
	return c
}

// activeWindow resolves the entry owning the current time slice plus how far
// into the whole schedule we are. ok=false when the schedule is exhausted.
func (c *ChainProvider) activeWindow(elapsed time.Duration) (chainEntry, bool) {
	round := c.round
	if round <= 0 {
		round = 60 * time.Second
	}
	if elapsed >= round*time.Duration(c.rounds) {
		return chainEntry{}, false
	}
	pos := elapsed % round
	for _, e := range c.entries {
		if e.provider == nil {
			continue // missing credentials — do not consume wall time
		}
		w := time.Duration(e.step.DurationSec) * time.Second
		if pos < w {
			return e, true
		}
		pos -= w
	}
	// All enabled entries lack credentials.
	return chainEntry{}, false
}

func (c *ChainProvider) now() time.Time {
	if c.timeNowFn != nil {
		return c.timeNowFn()
	}
	return time.Now()
}

// FetchMails polls whichever provider owns the current rotation window.
func (c *ChainProvider) FetchMails(ctx context.Context, since time.Time) ([]Mail, error) {
	c.mu.Lock()
	now := c.now()
	if c.started.IsZero() {
		c.started = now
		c.lastPoll = now
		c.logged = true
		for _, e := range c.entries {
			if e.provider == nil && len(e.missing) > 0 {
				c.skipped[e.step.Method] = true
			}
		}
	}
	start := c.started
	gap := c.pollGap
	last := c.lastPoll
	c.mu.Unlock()

	elapsed := now.Sub(start)
	entry, ok := c.activeWindow(elapsed)
	if !ok {
		return nil, nil
	}

	// Throttle: keep each poll at least pollGap apart so tight caller loops
	// cannot burn through the windows instantly.
	if wait := gap - now.Sub(last); wait > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
	c.mu.Lock()
	c.lastPoll = c.now()
	c.mu.Unlock()

	return entry.provider.FetchMails(ctx, since)
}

// ---------------------------------------------------------------------------
// Per-method credential requirements
// ---------------------------------------------------------------------------

// pickupMethodMissingCredentials lists required fields absent from info for a
// microsoft-family method (empty when ready to use).
func pickupMethodMissingCredentials(methodID string, info PickupInfo) []string {
	var missing []string
	require := func(vals ...bool) {
		for _, ok := range vals {
			if !ok {
				missing = append(missing, "")
			}
		}
	}
	switch methodID {
	case chainMethodNerver:
		require(info.Email != "", info.Password != "", info.ClientID != "", info.Token != "")
	case chainMethodXunyou, chainMethodGraph:
		require(info.Email != "", info.ClientID != "", info.Token != "")
	case chainMethodIMAP:
		require(info.Email != "", info.Password != "")
	}
	return missing
}
