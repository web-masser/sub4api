package service

import (
	"context"
	"log/slog"
	"strconv"
	"sync"
	"time"
)

// OpenAI 401 自动授权相关 Extra 键（账号级，存储于 accounts.extra）：
//
//	auto_reauth_enabled    (bool, 默认 true) 账号是否开启 401 自动授权
//	auto_reauth_fail_count (int64)              连续授权失败次数（成功后清零）
//	auto_reauth_status     (string)             最近一次自动授权状态：
//	                        AutoReauthStatusNone（未进行，默认）/ Queued / Running / Success / Failed
const (
	AutoReauthEnabledExtraKey   = "auto_reauth_enabled"
	AutoReauthFailCountExtraKey = "auto_reauth_fail_count"
	AutoReauthStatusExtraKey    = "auto_reauth_status"

	// AutoReauthStatus* 是账号级自动授权状态值（存储于 extra[auto_reauth_status]）。
	AutoReauthStatusNone        = "none"
	AutoReauthStatusChecking    = "checking"
	AutoReauthStatusCheckFailed = "check_failed"
	AutoReauthStatusQueued      = "queued"
	AutoReauthStatusRunning     = "running"
	AutoReauthStatusSuccess     = "success"
	AutoReauthStatusFailed      = "failed"

	AutoReauthMaxFailures   = 10
	AutoReauthRetryInterval = time.Minute

	// autoReauthSchedulingQuarantine is deliberately longer than the complete
	// retry window. The persistent schedulable=false flag is the primary guard;
	// this companion window also keeps Spark shadows out while a queued session
	// waits for a concurrency slot.
	autoReauthSchedulingQuarantine = 24 * time.Hour
)

var oauth401StateLocks sync.Map // account ID -> *sync.Mutex

// AcquireOAuth401StateLock serializes a 401 state transition with a successful
// reauthorization. It is shared with the handler layer so an old in-flight
// 401 cannot write a quarantine after new credentials have been committed.
func AcquireOAuth401StateLock(accountID int64) func() {
	if accountID <= 0 {
		return func() {}
	}
	actual, _ := oauth401StateLocks.LoadOrStore(accountID, &sync.Mutex{})
	mu, ok := actual.(*sync.Mutex)
	if !ok {
		mu = &sync.Mutex{}
		oauth401StateLocks.Store(accountID, mu)
	}
	mu.Lock()
	return mu.Unlock
}

// WithOAuth401StateLock runs fn while the account's 401 state lock is held.
// Keep the callback limited to database/cache state changes; upstream OAuth
// work must remain asynchronous.
func WithOAuth401StateLock(accountID int64, fn func()) {
	if fn == nil {
		return
	}
	unlock := AcquireOAuth401StateLock(accountID)
	defer unlock()
	fn()
}

// AutoReauthTrigger 由 401 检测点（RateLimitService）调用，触发 OpenAI OAuth
// 账号的自动授权流程。实现位于 handler 层（可访问 reauthorize 流程）。
type AutoReauthTrigger interface {
	TriggerOnOAuth401(ctx context.Context, account *Account)
}

// SetAutoReauthService 将自动授权触发实现注入 RateLimitService。
func (s *RateLimitService) SetAutoReauthService(t AutoReauthTrigger) {
	s.autoReauth = t
}

// autoReauthEnabled 判断账号是否开启 401 自动授权（缺失默认开启）。
func autoReauthEnabled(acct *Account) bool {
	if acct == nil {
		return false
	}
	if acct.Extra == nil {
		return true
	}
	if v, ok := acct.Extra[AutoReauthEnabledExtraKey].(bool); ok {
		return v
	}
	if vs := acct.getExtraString(AutoReauthEnabledExtraKey); vs != "" {
		if b, err := strconv.ParseBool(vs); err == nil {
			return b
		}
	}
	return true
}

// oauth401CredentialsChanged reports whether a request's account snapshot has
// been superseded by a refresh or reauthorization. A late 401 from that old
// snapshot must not disable the newly repaired account.
func oauth401CredentialsChanged(ctx context.Context, repo AccountRepository, attempted *Account) bool {
	if repo == nil || attempted == nil || attempted.ID <= 0 {
		return false
	}
	stateCtx := context.Background()
	if ctx != nil {
		stateCtx = context.WithoutCancel(ctx)
	}
	stateCtx, cancel := context.WithTimeout(stateCtx, 5*time.Second)
	defer cancel()

	latest, err := repo.GetByID(stateCtx, attempted.ID)
	if err != nil || latest == nil {
		return false
	}
	currentVersion := attempted.GetCredentialAsInt64("_token_version")
	latestVersion := latest.GetCredentialAsInt64("_token_version")
	if latestVersion > 0 && latestVersion > currentVersion {
		return true
	}

	// Older records may not have a version stamp yet. Compare both token
	// values in that case so the first reauthorization is still protected.
	if latestVersion == currentVersion {
		currentAccess := attempted.GetCredential("access_token")
		latestAccess := latest.GetCredential("access_token")
		if currentAccess != "" && latestAccess != "" && currentAccess != latestAccess {
			return true
		}
		currentRefresh := attempted.GetCredential("refresh_token")
		latestRefresh := latest.GetCredential("refresh_token")
		if currentRefresh != "" && latestRefresh != "" && currentRefresh != latestRefresh {
			return true
		}
	}
	return false
}

// prepareOAuth401AutoReauthLocked removes an account from every scheduling
// path before the asynchronous authorization session is queued. The caller
// must hold AcquireOAuth401StateLock for account.ID.
func prepareOAuth401AutoReauthLocked(
	ctx context.Context,
	repo AccountRepository,
	runtimeBlocker AccountRuntimeBlocker,
	account *Account,
) bool {
	if account == nil || repo == nil || account.Platform != PlatformOpenAI ||
		!account.IsOAuth() || !autoReauthEnabled(account) {
		return false
	}
	stateCtx := context.Background()
	if ctx != nil {
		stateCtx = context.WithoutCancel(ctx)
	}
	stateCtx, cancel := context.WithTimeout(stateCtx, 5*time.Second)
	defer cancel()

	// The in-memory bridge closes the race with a request already holding a
	// scheduler snapshot; the database flag makes the quarantine durable and
	// also excludes the account from token-refresh candidates.
	runtimeBlocked := runtimeBlocker != nil
	if runtimeBlocker != nil {
		runtimeBlocker.BlockAccountScheduling(account, time.Time{}, "oauth_401_auto_reauth")
	}
	schedulableErr := repo.SetSchedulable(stateCtx, account.ID, false)
	if schedulableErr != nil {
		slog.Warn("oauth_401_auto_reauth_set_unschedulable_failed", "account_id", account.ID, "error", schedulableErr)
	} else {
		runtimeBlocked = true
	}
	account.Schedulable = false

	until := time.Now().Add(autoReauthSchedulingQuarantine)
	reason := "OAuth 401: automatic reauthorization in progress"
	tempErr := repo.SetTempUnschedulable(stateCtx, account.ID, until, reason)
	if tempErr != nil {
		slog.Warn("oauth_401_auto_reauth_set_temp_unschedulable_failed", "account_id", account.ID, "error", tempErr)
	} else {
		account.TempUnschedulableUntil = &until
		account.TempUnschedulableReason = reason
		runtimeBlocked = true
	}
	return runtimeBlocked
}

// beginOAuth401AutoReauth starts the guarded transition for service paths that
// do not otherwise need to hold the account lock. It returns true only when
// this 401 should be handled by automatic reauthorization.
func beginOAuth401AutoReauth(
	ctx context.Context,
	repo AccountRepository,
	runtimeBlocker AccountRuntimeBlocker,
	account *Account,
	trigger AutoReauthTrigger,
	beforeTrigger func(),
) bool {
	if account == nil || trigger == nil || account.Platform != PlatformOpenAI ||
		!account.IsOAuth() || !autoReauthEnabled(account) {
		return false
	}
	// A nil repository is only used by isolated service tests and lightweight
	// callers. Preserve the trigger contract there; production wiring always
	// supplies the repository and therefore takes the durable quarantine path.
	if repo == nil {
		WithOAuth401StateLock(account.ID, func() { trigger.TriggerOnOAuth401(ctx, account) })
		return true
	}
	var started bool
	WithOAuth401StateLock(account.ID, func() {
		started = beginOAuth401AutoReauthLocked(ctx, repo, runtimeBlocker, account, trigger, beforeTrigger)
	})
	return started
}

// beginOAuth401AutoReauthLocked is the lock-held form used by the main
// upstream error path, which also needs to protect permanent 401 mutations.
func beginOAuth401AutoReauthLocked(
	ctx context.Context,
	repo AccountRepository,
	runtimeBlocker AccountRuntimeBlocker,
	account *Account,
	trigger AutoReauthTrigger,
	beforeTrigger func(),
) bool {
	if account == nil || trigger == nil || account.Platform != PlatformOpenAI ||
		!account.IsOAuth() || !autoReauthEnabled(account) {
		return false
	}
	if oauth401CredentialsChanged(ctx, repo, account) {
		return false
	}
	started := prepareOAuth401AutoReauthLocked(ctx, repo, runtimeBlocker, account)
	if !started {
		return false
	}
	if beforeTrigger != nil {
		beforeTrigger()
	}
	trigger.TriggerOnOAuth401(ctx, account)
	return true
}
