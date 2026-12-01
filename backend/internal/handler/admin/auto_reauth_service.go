// Package admin provides HTTP handlers for administrative operations.
package admin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MACOS-DO/sub4api/internal/reauthorize"
	"github.com/MACOS-DO/sub4api/internal/service"
)

// AutoReauthService implements service.AutoReauthTrigger: when an OpenAI OAuth
// account returns 401, it asynchronously re-runs the existing reauthorize
// flow. On failure it retries every 1 minute; after 10 consecutive failures it
// disables the account's auto-reauth config (extra["auto_reauth_enabled"]=false).
//
// The concrete implementation lives in the handler layer on purpose: it must
// reach both internal/service (account records) and internal/reauthorize (the
// authorization flow) without creating an import cycle (reauthorize → setup →
// service). It depends only on low-level components, so wiring it into
// RateLimitService does not create a provider cycle.
type AutoReauthService struct {
	admin       service.AdminService
	reauth      *reauthorize.Service
	invalidator service.TokenCacheInvalidator
	emails      *EmailManagementHandler

	active sync.Map // accountID -> struct{}

	// queued keeps the durable 401 quarantine intact before an account obtains
	// a concurrency slot. It is intentionally separate from active: active
	// deduplicates triggers, while queued drives the admin-visible status.
	queued sync.Map // accountID -> struct{}

	// limiter is a process-local, dynamically sized semaphore for expensive
	// OAuth sessions. A session keeps its slot across retries so a failing
	// account cannot create a second wave of concurrent authorization work.
	limiter autoReauthLimiter
}

type autoReauthLimiter struct {
	mu      sync.Mutex
	once    sync.Once
	wake    chan struct{}
	running int
}

func (l *autoReauthLimiter) init() {
	l.once.Do(func() { l.wake = make(chan struct{}) })
}

func (l *autoReauthLimiter) acquire(limitFn func() int) func() {
	l.init()
	for {
		limit := limitFn()
		if limit < 1 {
			limit = reauthorize.DefaultAutoReauthConcurrency
		}

		l.mu.Lock()
		if l.running < limit {
			l.running++
			l.mu.Unlock()
			return func() { l.release() }
		}
		wake := l.wake
		l.mu.Unlock()

		// Config changes are persisted by a separate handler, so use both a
		// release notification and a short poll to notice a raised limit.
		select {
		case <-wake:
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func (l *autoReauthLimiter) release() {
	l.mu.Lock()
	if l.running > 0 {
		l.running--
	}
	close(l.wake)
	l.wake = make(chan struct{})
	l.mu.Unlock()
}

// NewAutoReauthService builds the auto-reauth service.
func NewAutoReauthService(
	admin service.AdminService,
	reauth *reauthorize.Service,
	invalidator service.TokenCacheInvalidator,
	emails *EmailManagementHandler,
) *AutoReauthService {
	return &AutoReauthService{
		admin:       admin,
		reauth:      reauth,
		invalidator: invalidator,
		emails:      emails,
	}
}

// TriggerOnOAuth401 starts (asynchronously) one auto-reauthorization session
// for the given OpenAI OAuth account. A single session per account is
// guaranteed by the in-process active lock.
func (s *AutoReauthService) TriggerOnOAuth401(ctx context.Context, account *service.Account) {
	if s == nil || account == nil || account.Platform != service.PlatformOpenAI ||
		!account.IsOAuth() || !autoReauthConfigEnabled(account) {
		return
	}
	if _, busy := s.active.LoadOrStore(account.ID, struct{}{}); busy {
		return
	}
	s.queued.Store(account.ID, struct{}{})
	s.setStatus(context.Background(), account.ID, service.AutoReauthStatusQueued)
	go func() {
		defer func() {
			s.queued.Delete(account.ID)
			s.active.Delete(account.ID)
		}()
		s.runWithConcurrencyLimit(func() {
			// Mark the auto-reauth process as running so the admin UI can show an
			// in-progress state as soon as the session owns a concurrency slot.
			s.queued.Delete(account.ID)
			s.setStatus(context.Background(), account.ID, service.AutoReauthStatusRunning)
			s.runSession(account.ID)
		})
	}()
}

// runWithConcurrencyLimit runs fn after acquiring one of the bounded
// auto-reauth slots. The defer guarantees release on every return path,
// including panics, so queued accounts can continue.
func (s *AutoReauthService) runWithConcurrencyLimit(fn func()) {
	if fn == nil {
		return
	}
	release := s.limiter.acquire(s.autoReauthConcurrency)
	defer release()
	fn()
}

func (s *AutoReauthService) autoReauthConcurrency() int {
	if s.reauth != nil {
		if configured := s.reauth.Config().AutoReauthConcurrency; configured > 0 {
			return configured
		}
	}
	return reauthorize.DefaultAutoReauthConcurrency
}

// runSession executes the auto-reauthorization loop for one account:
// immediately run the first authorization, then on any failure write the
// failure to the job log, wait 1 minute and retry, up to autoReauthMaxFailures
// consecutive failures. Reaching the cap disables the account's auto-reauth
// config. Every failure path (pickup resolution, missing pickup info, or the
// upstream reauthorize run itself) goes through the same retry loop so a bad
// pickup config keeps retrying instead of silently stopping.
func (s *AutoReauthService) runSession(accountID int64) {
	ctx := context.Background()
	logStarted := false
	for {
		acct, err := s.admin.GetAccount(ctx, accountID)
		if err != nil || acct == nil {
			s.logFailure(accountID, &logStarted, "账号不存在或读取失败")
			slog.Warn("auto_reauth_account_missing", "account_id", accountID, "err", err)
			return
		}
		if acct.Platform != service.PlatformOpenAI || !acct.IsOAuth() {
			slog.Warn("auto_reauth_not_supported", "account_id", accountID, "platform", acct.Platform, "type", acct.Type)
			return
		}
		if !autoReauthConfigEnabled(acct) {
			// User turned it off (or the cap was reached already).
			return
		}

		// Resolve the pickup method + info, preferring the account's stored
		// pickup config; fall back to 邮箱管理 matching.
		methodID, group, pickupRaw, err := s.resolvePickup(ctx, acct)
		if err != nil {
			// Nothing to reauthorize with — count as a failure and retry; a
			// permanently unmatchable account disables itself after the cap.
			if !s.failAndMaybeRetry(ctx, accountID, &logStarted, err.Error()) {
				return
			}
			continue
		}
		if group == emailTypeKyon888 || methodID == emailTypeKyon888 {
			if !logStarted {
				s.reauth.BeginJob(accountID, emailTypeKyon888)
				logStarted = true
			}
			emit := func(level, message string) {
				s.reauth.AppendLog(accountID, level, message)
			}
			runErr := s.runKyon888AutoReauth(ctx, accountID, acct, pickupRaw, emit)
			if runErr == nil {
				s.reauth.AppendLog(accountID, "info", "自动授权成功，令牌已刷新")
				s.reauth.EndJob(accountID, "success", "")
				s.clearFailCount(ctx, accountID)
				s.setStatus(ctx, accountID, service.AutoReauthStatusSuccess)
				slog.Info("auto_reauth_succeeded", "account_id", accountID, "provider", emailTypeKyon888)
				return
			}
			if !s.failAndMaybeRetry(ctx, accountID, &logStarted, runErr.Error()) {
				return
			}
			continue
		}
		info := reauthorize.ParsePickupInfo(group, pickupRaw)
		if info.Email == "" {
			if name := strings.TrimSpace(acct.Name); name != "" && strings.Contains(name, "@") {
				info.Email = name
			}
		}
		if info.Email == "" && info.ResultToken == "" {
			if !s.failAndMaybeRetry(ctx, accountID, &logStarted, "取件信息缺少 email 或 resultToken") {
				return
			}
			continue
		}

		proxy := ""
		if acct.Proxy != nil {
			proxy = acct.Proxy.URL()
		}
		var proxyCandidates []string
		if all, perr := s.admin.GetAllProxies(ctx); perr == nil {
			for _, p := range all {
				if p.IsActive() && !p.IsExpired(time.Now()) {
					u := p.URL()
					if u != "" && u != proxy {
						proxyCandidates = append(proxyCandidates, u)
					}
				}
			}
		}

		// Establish the job log before the run so any (even early) outcome is
		// visible in the admin reauthorize-log modal. BeginJob resets on the
		// first entry only; later attempts keep appending to the same job.
		if !logStarted {
			s.reauth.BeginJob(accountID, methodID)
			logStarted = true
		}
		emit := func(level, message string) {
			s.reauth.AppendLog(accountID, level, message)
		}
		persist := func(result reauthorize.OAuthResult) error {
			return s.persistTokens(ctx, accountID, group, pickupRaw, result)
		}

		runErr := s.reauth.RunReauthorize(ctx, accountID, methodID, info, proxy, proxyCandidates, emit, persist)
		if runErr == nil {
			s.reauth.AppendLog(accountID, "info", "自动授权成功，令牌已刷新")
			s.reauth.EndJob(accountID, "success", "")
			s.clearFailCount(ctx, accountID)
			s.setStatus(ctx, accountID, service.AutoReauthStatusSuccess)
			slog.Info("auto_reauth_succeeded", "account_id", accountID)
			return
		}

		if !s.failAndMaybeRetry(ctx, accountID, &logStarted, runErr.Error()) {
			return
		}
	}
}

// failAndMaybeRetry records one failed auto-reauth attempt in both the job log
// and the account's extra, then either returns true (a 1 minute retry is
// scheduled via the outer loop) or false (the consecutive-failure cap was
// reached and the auto-reauth config was disabled).
func (s *AutoReauthService) failAndMaybeRetry(ctx context.Context, accountID int64, logStarted *bool, reason string) bool {
	if !*logStarted {
		s.reauth.BeginJob(accountID, "auto_reauth")
		*logStarted = true
	}
	s.reauth.AppendLog(accountID, "error", "授权失败: "+reason)
	s.reauth.EndJob(accountID, "failed", reason)
	s.recordFailure(ctx, accountID, reason)
	fails := s.failCount(ctx, accountID)
	slog.Warn("auto_reauth_failed", "account_id", accountID, "fail_count", fails, "err", reason)
	if fails >= service.AutoReauthMaxFailures {
		s.disableAutoReauth(ctx, accountID)
		s.reauth.AppendLog(accountID, "error",
			fmt.Sprintf("连续失败 %d 次已达上限，401 自动授权已自动关闭（账号配置可重新开启）", fails))
		slog.Warn("auto_reauth_disabled_after_max_failures", "account_id", accountID, "fail_count", fails)
		return false
	}
	// Wait 1 minute before the next attempt.
	time.Sleep(service.AutoReauthRetryInterval)
	return true
}

// logFailure is a tiny helper for terminal config errors that should not
// trigger a retry loop (the account itself disappeared) but still surface in
// the job modal.
func (s *AutoReauthService) logFailure(accountID int64, logStarted *bool, reason string) {
	if !*logStarted {
		s.reauth.BeginJob(accountID, "auto_reauth")
		*logStarted = true
	}
	s.reauth.AppendLog(accountID, "error", reason)
	s.reauth.EndJob(accountID, "failed", reason)
}

// resolvePickup determines method/group/pickupRaw for an account. The stored
// pickup_info on the account wins; otherwise 邮箱管理 records are matched by
// the account's email candidates.
func (s *AutoReauthService) resolvePickup(ctx context.Context, acct *service.Account) (methodID, group, pickupRaw string, err error) {
	group = "microsoft"
	if v, ok := acct.Extra["pickup_group"].(string); ok && strings.TrimSpace(v) != "" {
		group = v
	}
	if pi, ok := acct.Extra["pickup_info"].(string); ok && strings.TrimSpace(pi) != "" {
		if group == emailType2FA || group == "totp" {
			if pm, ok := acct.Extra["pickup_method"].(string); ok && strings.TrimSpace(pm) != "" && pm == reauthorize.MethodPasswordTOTP {
				return pm, emailType2FA, pi, nil
			}
			return reauthorize.MethodPasswordTOTP, emailType2FA, pi, nil
		}
		if pm, ok := acct.Extra["pickup_method"].(string); ok && strings.TrimSpace(pm) != "" && reauthorize.PickupMethodByID(pm) != nil {
			return pm, group, pi, nil
		}
		if pm, ok := acct.Extra["pickup_method"].(string); ok && strings.TrimSpace(pm) != "" && pm == reauthorize.MethodPasswordTOTP {
			return pm, reauthorize.GroupPasswordTOTP, pi, nil
		}
		if pm, ok := acct.Extra["pickup_method"].(string); ok && strings.TrimSpace(pm) != "" && pm == "ac_latest" {
			return pm, group, pi, nil
		}
		// Stored pickup_info with a default method: derive from group.
		switch group {
		case emailType2FA, "totp":
			return reauthorize.MethodPasswordTOTP, emailType2FA, pi, nil
		case "icloud":
			return "icloud_show", group, pi, nil
		case "ac":
			return "ac_latest", group, pi, nil
		case emailTypeCamodel:
			return "microsoft_auto", emailTypeMicrosoft, pi, nil
		default:
			return "microsoft_auto", "microsoft", pi, nil
		}
	}

	// Fall back to 邮箱管理 matching.
	if s.emails != nil {
		candidates := make([]string, 0, 3)
		candidates = append(candidates, acct.Name)
		if pi, ok := acct.Extra["pickup_info"].(string); ok {
			if email := strings.TrimSpace(strings.Split(pi, "----")[0]); email != "" {
				candidates = append(candidates, email)
			}
		}
		if email, ok := acct.Extra["email"].(string); ok && strings.TrimSpace(email) != "" {
			candidates = append(candidates, email)
		}
		if email, ok := acct.Credentials["email"].(string); ok && strings.TrimSpace(email) != "" {
			candidates = append(candidates, email)
		}
		type match struct {
			group string
			pi    string
			meth  string
		}
		var best *match
		priority := emailMatchPriority()
		for _, cand := range candidates {
			records, _ := s.emails.FindByEmail(ctx, cand)
			for _, rec := range records {
				switch rec.Type {
				case emailType2FA:
					if rec.Password == "" || rec.TotpSecret == "" {
						continue
					}
					raw := strings.Join([]string{rec.Email, rec.Password, rec.TotpSecret}, "----")
					if best == nil || priority[emailType2FA] < priority[best.group] {
						best = &match{group: emailType2FA, pi: raw, meth: reauthorize.MethodPasswordTOTP}
					}
				case emailTypeMicrosoft:
					if !hasMicrosoftPickup(rec) {
						continue
					}
					raw := microsoftPickupRaw(rec)
					if best == nil || priority[emailTypeMicrosoft] < priority[best.group] {
						best = &match{group: emailTypeMicrosoft, pi: raw, meth: "microsoft_auto"}
					}
				case emailTypeCamodel:
					if !hasMicrosoftPickup(rec) {
						continue
					}
					raw := microsoftPickupRaw(rec)
					if best == nil || priority[emailTypeCamodel] < priority[best.group] {
						best = &match{group: emailTypeMicrosoft, pi: raw, meth: "microsoft_auto"}
					}
				case emailTypeICloud:
					if rec.PickupAddress == "" || rec.PickupAddress == "-" {
						continue
					}
					raw := strings.Join([]string{rec.Email, rec.PickupAddress}, "----")
					if best == nil || priority[emailTypeICloud] < priority[best.group] {
						best = &match{group: emailTypeICloud, pi: raw, meth: "icloud_show"}
					}
				case emailTypeAC:
					if rec.ResultToken == "" || rec.ResultToken == "-" {
						continue
					}
					raw := rec.ResultToken
					if rec.Email != "" {
						raw = strings.Join([]string{rec.Email, rec.ResultToken}, "----")
					}
					if best == nil || priority[emailTypeAC] < priority[best.group] {
						best = &match{group: emailTypeAC, pi: raw, meth: "ac_latest"}
					}
				case emailTypeKyon888:
					if rec.Email == "" {
						continue
					}
					if best == nil || priority[emailTypeKyon888] < priority[best.group] {
						best = &match{group: emailTypeKyon888, pi: rec.Email, meth: emailTypeKyon888}
					}
				}
			}
		}
		if best != nil {
			return best.meth, best.group, best.pi, nil
		}
	}
	return "", "", "", fmt.Errorf("未找到该账号的取件信息（账号 Extra 与邮箱管理均无匹配），请先在邮箱管理中导入该账号邮箱")
}

func (s *AutoReauthService) runKyon888AutoReauth(
	ctx context.Context,
	accountID int64,
	acct *service.Account,
	email string,
	emit func(level, message string),
) error {
	if s.emails == nil {
		return errors.New("邮箱管理模块未初始化，无法使用 kyon888 自动授权")
	}
	if emit == nil {
		emit = func(string, string) {}
	}
	rec, err := s.findKyon888Record(ctx, acct, email)
	if err != nil {
		return err
	}

	emit("info", "正在提交 kyon888 401 自动授权请求")
	result, providerErr := s.emails.authorizeKyon888(ctx, []string{rec.Email}, kyon888AuthorizeOptions{}, emit)
	if result == nil {
		if providerErr == nil {
			providerErr = errors.New("kyon888 returned an empty result")
		}
		emit("error", "kyon888 授权失败: "+providerErr.Error())
		return providerErr
	}

	job := firstKyon888JobForEmail(result.Jobs, rec.Email)
	authRaw := result.Raw
	if job != nil && len(job.Raw) > 0 {
		authRaw = job.Raw
	}
	credentials := kyon888CredentialsFromRecord(rec)
	if job != nil {
		credentials = mergeKyon888Credentials(job.Credentials, credentials)
	}
	credentials = enrichKyon888Credentials(credentials)

	if providerErr != nil {
		_ = s.emails.UpdateKyon888AuthResult(ctx, rec.ID, "failed", providerErr.Error(), result.BatchID, kyon888JobID(job), authRaw, credentials)
		emit("error", "kyon888 授权失败: "+providerErr.Error())
		return providerErr
	}
	if !credentials.hasAccessToken() {
		err := errors.New("kyon888 authorization completed but no access_token was returned or imported")
		_ = s.emails.UpdateKyon888AuthResult(ctx, rec.ID, "failed", err.Error(), result.BatchID, kyon888JobID(job), authRaw, credentials)
		emit("error", err.Error())
		return err
	}

	emit("info", "kyon888 授权完成，正在刷新 OpenAI OAuth 账号")
	if err := s.persistKyon888Tokens(ctx, accountID, credentials); err != nil {
		_ = s.emails.UpdateKyon888AuthResult(ctx, rec.ID, "failed", err.Error(), result.BatchID, kyon888JobID(job), authRaw, credentials)
		emit("error", "刷新 OpenAI 账号失败: "+err.Error())
		return err
	}
	if err := s.emails.UpdateKyon888AuthResult(ctx, rec.ID, "authorized", "", result.BatchID, kyon888JobID(job), authRaw, credentials); err != nil {
		emit("warn", "授权已完成，但邮箱记录状态保存失败: "+err.Error())
	}
	emit("success", "kyon888 401 自动授权成功")
	return nil
}

func (s *AutoReauthService) findKyon888Record(ctx context.Context, acct *service.Account, email string) (*EmailRecord, error) {
	return findKyon888EmailRecord(ctx, s.emails, acct, email)
}

func (s *AutoReauthService) persistKyon888Tokens(ctx context.Context, accountID int64, credentials kyon888Credentials) error {
	return persistKyon888TokensForAccount(ctx, s.admin, s.invalidator, accountID, credentials)
}

// persistTokens mirrors ReauthorizeHandler.persistTokens.
func (s *AutoReauthService) persistTokens(ctx context.Context, accountID int64, methodGroup, pickupRaw string, result reauthorize.OAuthResult) error {
	// Keep the 401 quarantine and the successful token commit mutually
	// exclusive. A request that started with the old token may finish after
	// this callback; its 401 handler will observe the new token and ignore it.
	unlock := service.AcquireOAuth401StateLock(accountID)
	defer unlock()

	account, err := s.admin.GetAccount(ctx, accountID)
	if err != nil {
		return err
	}
	creds := map[string]any{
		"access_token":  result.AccessToken,
		"refresh_token": result.RefreshToken,
	}
	creds = service.SanitizeStoredCredentials(account.Platform, creds)

	extra := result.Extra
	if extra == nil {
		extra = map[string]any{}
	}
	if result.Extra != nil {
		if pm, ok := result.Extra["pickup_method"]; ok {
			extra["pickup_method"] = pm
		}
	}
	if methodGroup != "" {
		extra["pickup_group"] = methodGroup
	}
	if pickupRaw != "" {
		extra["pickup_info"] = pickupRaw
	}
	if err := service.ValidateOpenAILongContextBillingExtra(account.Platform, extra); err != nil {
		return err
	}

	updated, err := s.admin.UpdateAccount(ctx, accountID, &service.UpdateAccountInput{
		Type:        service.AccountTypeOAuth,
		Credentials: creds,
		Status:      service.StatusActive,
	})
	if err != nil {
		return err
	}
	if len(extra) > 0 {
		if xerr := s.admin.UpdateAccountExtra(ctx, accountID, extra); xerr != nil {
			slog.Warn("auto_reauth.update_extra_failed", "account_id", accountID, "err", xerr)
		}
	}
	if cleared, cerr := s.admin.ClearAccountError(ctx, accountID); cerr != nil {
		slog.Warn("auto_reauth.clear_error_failed", "account_id", accountID, "err", cerr)
	} else if cleared != nil {
		updated = cleared
	}
	// 自动授权成功后恢复调度：OpenAI OAuth 账号在 401 处理时可能已被 SetError 置为
	// schedulable=false（或原本处于错误/暂定状态），授权成功意味着令牌已恢复有效，
	// 这里必须把 schedulable 重置回 true，让账号自动回到调度池，无需管理员手动开启。
	if sched, serr := s.admin.SetAccountSchedulable(ctx, accountID, true); serr != nil {
		slog.Warn("auto_reauth.set_schedulable_failed", "account_id", accountID, "err", serr)
	} else if sched != nil {
		updated = sched
	}
	if s.invalidator != nil && updated.IsOAuth() {
		if ierr := s.invalidator.InvalidateToken(ctx, updated); ierr != nil {
			slog.Warn("auto_reauth.invalidate_token_failed", "account_id", accountID, "err", ierr)
		}
	}
	return nil
}

// autoReauthConfigEnabled reads extra["auto_reauth_enabled"] (default true).
func autoReauthConfigEnabled(acct *service.Account) bool {
	if acct == nil {
		return false
	}
	if acct.Extra == nil {
		return true
	}
	if v, ok := acct.Extra["auto_reauth_enabled"].(bool); ok {
		return v
	}
	if vs := acct.Extra[service.AutoReauthEnabledExtraKey]; vs != nil {
		switch t := vs.(type) {
		case bool:
			return t
		case string:
			if b, err := strconv.ParseBool(t); err == nil {
				return b
			}
		case float64:
			return t != 0
		}
	}
	return true
}

// failCount reads the stored value of extra["auto_reauth_fail_count"].
func (s *AutoReauthService) failCount(ctx context.Context, accountID int64) int64 {
	acct, err := s.admin.GetAccount(ctx, accountID)
	if err != nil || acct == nil || acct.Extra == nil {
		return 0
	}
	switch v := acct.Extra["auto_reauth_fail_count"].(type) {
	case float64:
		return int64(v)
	case string:
		n, _ := strconv.ParseInt(v, 10, 64)
		return n
	case int:
		return int64(v)
	case int64:
		return v
	}
	return 0
}

// recordFailure increments the stored fail count and marks the account's
// auto-reauth status as failed so the admin UI can surface both the failure
// state and the persisted reauthorize log.
func (s *AutoReauthService) recordFailure(ctx context.Context, accountID int64, reason string) {
	cur := s.failCount(ctx, accountID)
	s.updateExtra(ctx, accountID, map[string]any{
		service.AutoReauthFailCountExtraKey: cur + 1,
		service.AutoReauthStatusExtraKey:    service.AutoReauthStatusFailed,
		"auto_reauth_last_error":            truncate(reason, 300),
		"auto_reauth_last_error_at":         time.Now().Format(time.RFC3339),
	})
}

// clearFailCount resets the stored fail count after a success.
func (s *AutoReauthService) clearFailCount(ctx context.Context, accountID int64) {
	s.updateExtra(ctx, accountID, map[string]any{
		service.AutoReauthFailCountExtraKey: 0,
	})
}

// disableAutoReauth turns the account's auto-reauth config off.
func (s *AutoReauthService) disableAutoReauth(ctx context.Context, accountID int64) {
	s.updateExtra(ctx, accountID, map[string]any{
		service.AutoReauthEnabledExtraKey: false,
	})
	slog.Warn("auto_reauth_disabled_after_max_failures", "account_id", accountID)
}

// setStatus persists the account's auto-reauth status (extra["auto_reauth_status"]).
func (s *AutoReauthService) setStatus(ctx context.Context, accountID int64, status string) {
	s.updateExtra(ctx, accountID, map[string]any{
		service.AutoReauthStatusExtraKey: status,
	})
}

func (s *AutoReauthService) updateExtra(ctx context.Context, accountID int64, m map[string]any) {
	if err := s.admin.UpdateAccountExtra(ctx, accountID, m); err != nil {
		slog.Warn("auto_reauth.update_extra_failed", "account_id", accountID, "err", err)
	}
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}
