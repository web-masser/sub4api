// Package admin provides HTTP handlers for administrative operations.
package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MACOS-DO/sub4api/internal/pkg/response"
	"github.com/MACOS-DO/sub4api/internal/reauthorize"
	"github.com/MACOS-DO/sub4api/internal/service"

	"github.com/gin-gonic/gin"
)

// ReauthorizeHandler exposes the “重新授权” auto-auth flow for OpenAI OAuth
// accounts plus the phone-pool / config / 授权日志 endpoints. The protocol
// itself lives in internal/reauthorize (an isolated package).
type ReauthorizeHandler struct {
	svc            *reauthorize.Service
	accountHandler *AccountHandler // reuses adminService + tokenCacheInvalidator
	emails         *EmailManagementHandler
	active         sync.Map // accountID -> struct{}
}

// NewReauthorizeHandler builds the handler sharing the AccountHandler's
// adminService / token cache invalidator.
func NewReauthorizeHandler(svc *reauthorize.Service, accountHandler *AccountHandler, emails *EmailManagementHandler) *ReauthorizeHandler {
	return &ReauthorizeHandler{svc: svc, accountHandler: accountHandler, emails: emails}
}

func (h *ReauthorizeHandler) admin() service.AdminService {
	return h.accountHandler.adminService
}

func (h *ReauthorizeHandler) invalidator() service.TokenCacheInvalidator {
	return h.accountHandler.tokenCacheInvalidator
}

// ---------------------------------------------------------------------------
// SSE writer
// ---------------------------------------------------------------------------

type sseStream struct {
	c       *gin.Context
	started bool
}

func (s *sseStream) begin() {
	if s.started {
		return
	}
	s.started = true
	h := s.c.Writer.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no")
	s.flush()
}

func (s *sseStream) flush() {
	if f, ok := s.c.Writer.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *sseStream) event(name, data string) {
	s.begin()
	_, _ = fmt.Fprintf(s.c.Writer, "event: %s\ndata: %s\n\n", name, data)
	s.flush()
}

// ReauthorizeRequest is the body of POST /accounts/:id/reauthorize.
type ReauthorizeRequest struct {
	// Method is a PickupMethod id (microsoft_graph / microsoft_520 /
	// microsoft_imap / microsoft_outlook_web / icloud_show / ac_latest /
	// yydsmail) or password_totp. Empty or "auto" resolves from 邮箱管理
	// automatically.
	Method string `json:"method"`
	// PickupInfo is the "----" separated 取件串. Empty falls back to the value
	// already stored in the account's extra["pickup_info"].
	PickupInfo string `json:"pickup_info"`
	// Proxy overrides the account proxy for this run (host:port[:user:pass]).
	Proxy string `json:"proxy"`
}

// Reauthorize streams the auto-auth steps as SSE events.
// POST /api/v1/admin/accounts/:id/reauthorize
func (h *ReauthorizeHandler) Reauthorize(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}
	var req ReauthorizeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	ctx := c.Request.Context()

	// Validate the account before we start streaming.
	existing, err := h.admin().GetAccount(ctx, accountID)
	if err != nil {
		response.NotFound(c, "Account not found")
		return
	}
	if existing.Platform != service.PlatformOpenAI || !existing.IsOAuth() {
		response.BadRequest(c, "仅支持 openai 平台的 OAuth 账号重新授权")
		return
	}

	// Resolve method + info. When req.Method is empty or "auto", look up the
	// matching 邮箱管理 record for this account's email and derive both.
	methodID := strings.TrimSpace(req.Method)
	methodGroup := "microsoft"
	pickupRaw := req.PickupInfo
	acCookie := ""
	acAuth := ""
	var matchInfo *resolvedAutoMethod

	if methodID == "" || methodID == "auto" || methodID == "microsoft_auto" {
		// -- auto-match from 邮箱管理 --
		var matchErr error
		matchInfo, matchErr = h.resolveAutoMethod(ctx, existing)
		if matchErr != nil {
			response.BadRequest(c, matchErr.Error())
			return
		}
		methodID = matchInfo.methodID
		methodGroup = matchInfo.group
		pickupRaw = matchInfo.pickupRaw
		acCookie = matchInfo.acCookie
		acAuth = matchInfo.acAuth
		if methodID == "microsoft_auto" {
			// For the chain provider we still need the "microsoft" group info.
			methodGroup = "microsoft"
		}
	} else {
		if methodID == emailTypeKyon888 {
			methodGroup = emailTypeKyon888
		} else if methodID == reauthorize.MethodPasswordTOTP {
			methodGroup = reauthorize.GroupPasswordTOTP
		} else {
			method := reauthorize.PickupMethodByID(methodID)
			if method == nil {
				response.BadRequest(c, "未知取件方式: "+methodID)
				return
			}
			methodGroup = method.Group
		}
	}

	if strings.TrimSpace(pickupRaw) == "" {
		if v, ok := existing.Extra["pickup_info"].(string); ok && strings.TrimSpace(v) != "" {
			pickupRaw = v
		}
	}

	if methodGroup == emailTypeKyon888 || methodID == emailTypeKyon888 {
		if strings.TrimSpace(pickupRaw) == "" {
			response.BadRequest(c, "kyon888 重新授权缺少邮箱")
			return
		}
		// One concurrent reauthorization per account.
		if _, busy := h.active.LoadOrStore(accountID, struct{}{}); busy {
			response.BadRequest(c, "该账号已有进行中的重新授权任务")
			return
		}
		defer h.active.Delete(accountID)

		h.svc.BeginJob(accountID, emailTypeKyon888)
		stream := &sseStream{c: c}
		emit := func(level, message string) {
			h.svc.AppendLog(accountID, level, message)
			line, _ := json.Marshal(reauthorize.LogEntry{
				Time:    time.Now().Format(time.RFC3339),
				Level:   level,
				Message: message,
			})
			stream.event("log", string(line))
		}

		runErr := h.runKyon888AccountReauthorize(ctx, accountID, existing, pickupRaw, matchInfo, emit)
		if runErr != nil {
			msg := runErr.Error()
			emit("error", "[授权] 失败: "+msg)
			h.svc.EndJob(accountID, "failed", msg)
			out, _ := json.Marshal(map[string]any{"success": false, "error": msg})
			stream.event("result", string(out))
			return
		}
		h.svc.EndJob(accountID, "success", "")
		out, _ := json.Marshal(map[string]any{"success": true, "error": ""})
		stream.event("result", string(out))
		return
	}

	info := reauthorize.ParsePickupInfo(methodGroup, pickupRaw)
	info.ACCookie = acCookie
	info.ACAuthorization = acAuth
	// Fill email from account name/candidates if still empty (AC single-token
	// format or iCloud records with missing email).
	if info.Email == "" {
		if name := strings.TrimSpace(existing.Name); name != "" && strings.Contains(name, "@") {
			info.Email = name
		}
	}
	if info.Email == "" && info.ResultToken == "" {
		response.BadRequest(c, "取件信息缺少 email 或 resultToken（微软格式: email----password----clientid----token；2FA: email----password----BASE32密钥；iCloud: email----http://.../show/...；AC: resultToken）")
		return
	}
	proxy := req.Proxy
	if proxy == "__none__" {
		proxy = "" // explicitly no proxy; RunReauthorize will see empty and we skip default fallback
	} else if proxy == "" && existing.Proxy != nil {
		proxy = existing.Proxy.URL()
	}

	// Build proxy fallback list: all active proxies from IP management.
	// When the primary proxy fails, RunReauthorize automatically tries the next.
	var proxyCandidates []string
	if proxy != "" {
		if allProxies, perr := h.admin().GetAllProxies(ctx); perr == nil {
			for _, p := range allProxies {
				if p.IsActive() && !p.IsExpired(time.Now()) {
					u := p.URL()
					if u != "" && u != proxy {
						proxyCandidates = append(proxyCandidates, u)
					}
				}
			}
		}
	}

	// One concurrent reauthorization per account.
	if _, busy := h.active.LoadOrStore(accountID, struct{}{}); busy {
		response.BadRequest(c, "该账号已有进行中的重新授权任务")
		return
	}
	defer h.active.Delete(accountID)

	h.svc.BeginJob(accountID, methodID)
	stream := &sseStream{c: c}
	emit := func(level, message string) {
		h.svc.AppendLog(accountID, level, message)
		line, _ := json.Marshal(reauthorize.LogEntry{
			Time:    time.Now().Format(time.RFC3339),
			Level:   level,
			Message: message,
		})
		stream.event("log", string(line))
	}

	persist := func(result reauthorize.OAuthResult) error {
		return h.persistTokens(ctx, accountID, methodGroup, pickupRaw, result)
	}

	runErr := h.svc.RunReauthorize(ctx, accountID, methodID, info, proxy, proxyCandidates, emit, persist)
	if runErr != nil {
		msg := runErr.Error()
		emit("error", "[授权] 失败: "+msg)
		h.svc.EndJob(accountID, "failed", msg)
		out, _ := json.Marshal(map[string]any{"success": false, "error": msg})
		stream.event("result", string(out))
		return
	}
	h.svc.EndJob(accountID, "success", "")
	out, _ := json.Marshal(map[string]any{"success": true, "error": ""})
	stream.event("result", string(out))
}

// ---------------------------------------------------------------------------
// Auto-match helpers (从邮箱管理自动匹配取件方式)
// ---------------------------------------------------------------------------

type resolvedAutoMethod struct {
	recordID  int64
	methodID  string
	group     string
	pickupRaw string
	acCookie  string
	acAuth    string
}

// resolveAutoMethod looks up the 邮箱管理 record matching the account's email
// candidates (name → pickup_info email → extra.email → credentials.email) and
// derives the pickup method+info automatically.
func (h *ReauthorizeHandler) resolveAutoMethod(ctx context.Context, acct *service.Account) (*resolvedAutoMethod, error) {
	if h.emails == nil {
		return nil, fmt.Errorf("邮箱管理模块未初始化，无法自动匹配取件方式，请先在邮箱管理中导入账号")
	}
	// Gather candidates from multiple sources.
	candidates := make([]string, 0, 4)
	appendCandidate := func(value string) {
		value = strings.TrimSpace(value)
		if value == "" {
			return
		}
		for _, existing := range candidates {
			if strings.EqualFold(existing, value) {
				return
			}
		}
		candidates = append(candidates, value)
	}
	appendCandidate(acct.Name)
	if pi, ok := acct.Extra["pickup_info"].(string); ok {
		if email := strings.TrimSpace(strings.Split(pi, "----")[0]); email != "" {
			appendCandidate(email)
		}
	}
	if email, ok := acct.Extra["email"].(string); ok && strings.TrimSpace(email) != "" {
		appendCandidate(email)
	}
	if email, ok := acct.Credentials["email"].(string); ok && strings.TrimSpace(email) != "" {
		appendCandidate(email)
	}

	// Try each candidate against 邮箱管理.
	type matchResult struct {
		record EmailRecord
		pi     string
		acCk   string
		acAu   string
		method string
	}
	var best *matchResult
	priority := emailMatchPriority()

	for _, cand := range candidates {
		records, _ := h.emails.FindByEmail(ctx, cand)
		for _, rec := range records {
			switch rec.Type {
			case emailType2FA:
				if rec.Password == "" || rec.TotpSecret == "" {
					continue
				}
				raw := strings.Join([]string{rec.Email, rec.Password, rec.TotpSecret}, "----")
				if best == nil || priority[emailType2FA] < priority[best.record.Type] {
					best = &matchResult{record: rec, pi: raw, method: reauthorize.MethodPasswordTOTP}
				}
			case emailTypeMicrosoft:
				if !hasMicrosoftPickup(rec) {
					continue
				}
				raw := microsoftPickupRaw(rec)
				if best == nil || priority[emailTypeMicrosoft] < priority[best.record.Type] {
					best = &matchResult{record: rec, pi: raw, method: "microsoft_auto"}
				}
			case emailTypeCamodel:
				if !hasMicrosoftPickup(rec) {
					continue
				}
				raw := microsoftPickupRaw(rec)
				if best == nil || priority[emailTypeCamodel] < priority[best.record.Type] {
					best = &matchResult{record: rec, pi: raw, method: "microsoft_auto"}
				}
			case emailTypeICloud:
				if rec.PickupAddress == "" || rec.PickupAddress == "-" {
					continue
				}
				raw := strings.Join([]string{rec.Email, rec.PickupAddress}, "----")
				if best == nil || priority[emailTypeICloud] < priority[best.record.Type] {
					best = &matchResult{record: rec, pi: raw, method: "icloud_show"}
				}
			case emailTypeAC:
				if rec.ResultToken == "" || rec.ResultToken == "-" {
					continue
				}
				cookie, auth := h.emails.ACCredentials(ctx)
				// Include email in raw so ParsePickupInfo can populate info.Email.
				raw := rec.ResultToken
				if rec.Email != "" {
					raw = strings.Join([]string{rec.Email, rec.ResultToken}, "----")
				}
				if best == nil || priority[emailTypeAC] < priority[best.record.Type] {
					best = &matchResult{
						record: rec, pi: raw,
						method: "ac_latest",
						acCk:   cookie, acAu: auth,
					}
				}
			case emailTypeKyon888:
				if strings.TrimSpace(rec.Email) == "" {
					continue
				}
				if best == nil || priority[emailTypeKyon888] < priority[best.record.Type] {
					best = &matchResult{record: rec, pi: rec.Email, method: emailTypeKyon888}
				}
			}
		}
	}

	if best == nil {
		return nil, fmt.Errorf("邮箱管理中未找到匹配的取件记录（已尝试: %s），请先在邮箱管理中导入该账号的邮箱", strings.Join(candidates, ", "))
	}
	group := best.record.Type
	if group == emailTypeCamodel {
		group = emailTypeMicrosoft
	}
	return &resolvedAutoMethod{
		recordID:  best.record.ID,
		methodID:  best.method,
		group:     group,
		pickupRaw: best.pi,
		acCookie:  best.acCk,
		acAuth:    best.acAu,
	}, nil
}

func (h *ReauthorizeHandler) runKyon888AccountReauthorize(
	ctx context.Context,
	accountID int64,
	acct *service.Account,
	email string,
	resolved *resolvedAutoMethod,
	emit func(level, message string),
) error {
	if h.emails == nil {
		return errors.New("邮箱管理模块未初始化，无法使用 kyon888 自动授权")
	}
	if emit == nil {
		emit = func(string, string) {}
	}

	var rec *EmailRecord
	if resolved != nil && resolved.recordID > 0 {
		found, err := h.emails.FindEmailRecordByID(ctx, resolved.recordID)
		if err == nil && found != nil && found.Type == emailTypeKyon888 {
			rec = found
		}
	}
	if rec == nil {
		found, err := findKyon888EmailRecord(ctx, h.emails, acct, email)
		if err != nil {
			return err
		}
		rec = found
	}

	emit("info", "正在提交 kyon888 账号重新授权请求")
	result, providerErr := h.emails.authorizeKyon888(ctx, []string{rec.Email}, kyon888AuthorizeOptions{}, emit)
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
		_ = h.emails.UpdateKyon888AuthResult(ctx, rec.ID, "failed", providerErr.Error(), result.BatchID, kyon888JobID(job), authRaw, credentials)
		emit("error", "kyon888 授权失败: "+providerErr.Error())
		return providerErr
	}
	if !credentials.hasAccessToken() {
		err := errors.New("kyon888 authorization completed but no access_token was returned or imported")
		_ = h.emails.UpdateKyon888AuthResult(ctx, rec.ID, "failed", err.Error(), result.BatchID, kyon888JobID(job), authRaw, credentials)
		emit("error", err.Error())
		return err
	}

	emit("info", "kyon888 授权完成，正在刷新当前 OpenAI OAuth 账号")
	if err := persistKyon888TokensForAccount(ctx, h.admin(), h.invalidator(), accountID, credentials); err != nil {
		_ = h.emails.UpdateKyon888AuthResult(ctx, rec.ID, "failed", err.Error(), result.BatchID, kyon888JobID(job), authRaw, credentials)
		emit("error", "刷新 OpenAI 账号失败: "+err.Error())
		return err
	}
	if err := h.emails.UpdateKyon888AuthResult(ctx, rec.ID, "authorized", "", result.BatchID, kyon888JobID(job), authRaw, credentials); err != nil {
		emit("warn", "授权已完成，但邮箱记录状态保存失败: "+err.Error())
	}
	emit("success", "kyon888 账号重新授权成功")
	return nil
}

// ReauthorizeMatch previews the auto-match result for an account without
// starting a reauthorize job.
// GET /api/v1/admin/accounts/:id/reauthorize-match
func (h *ReauthorizeHandler) ReauthorizeMatch(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}
	ctx := c.Request.Context()
	acct, err := h.admin().GetAccount(ctx, accountID)
	if err != nil {
		response.NotFound(c, "Account not found")
		return
	}
	resolved, resolveErr := h.resolveAutoMethod(ctx, acct)
	if resolveErr != nil {
		response.Success(c, gin.H{"matched": false, "error": resolveErr.Error()})
		return
	}
	response.Success(c, gin.H{
		"matched":     true,
		"method_id":   resolved.methodID,
		"group":       resolved.group,
		"pickup_info": resolved.pickupRaw,
	})
}

// ---------------------------------------------------------------------------
// Pickup config (取件配置)
// ---------------------------------------------------------------------------

// PickupConfigView is the unified response for GET/PUT /reauthorize/pickup-config.
type PickupConfigView struct {
	Steps    []reauthorize.PickupChainStep `json:"steps"`
	Repeat   int                           `json:"repeat_rounds"`
	TotalSec int                           `json:"total_duration_sec"`
}

// GetPickupConfig returns the current 取件轮询链 config.
// GET /api/v1/admin/reauthorize/pickup-config
func (h *ReauthorizeHandler) GetPickupConfig(c *gin.Context) {
	cfg := h.svc.Config()
	steps := reauthorize.NormalizePickupChain(cfg.MicrosoftPickupChain)
	totalSec := 0
	for _, s := range steps {
		if s.Enabled {
			totalSec += s.DurationSec
		}
	}
	repeat := cfg.PickupRepeatRounds
	if repeat < 0 {
		repeat = 0
	}
	totalDurationSec := totalSec * (repeat + 1)
	response.Success(c, PickupConfigView{Steps: steps, Repeat: repeat, TotalSec: totalDurationSec})
}

// UpdatePickupConfigRequest is the body of PUT /reauthorize/pickup-config.
type UpdatePickupConfigRequest struct {
	Steps  *[]reauthorize.PickupChainStep `json:"steps"`
	Repeat *int                           `json:"repeat_rounds"`
}

// UpdatePickupConfig persists 取件轮询链 config changes.
// PUT /api/v1/admin/reauthorize/pickup-config
func (h *ReauthorizeHandler) UpdatePickupConfig(c *gin.Context) {
	var req UpdatePickupConfigRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	cfg, err := h.svc.UpdateConfig(func(v *reauthorize.Config) {
		if req.Steps != nil {
			v.MicrosoftPickupChain = reauthorize.NormalizePickupChain(*req.Steps)
		}
		if req.Repeat != nil {
			v.PickupRepeatRounds = *req.Repeat
		}
	})
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	steps := reauthorize.NormalizePickupChain(cfg.MicrosoftPickupChain)
	totalSec := 0
	for _, s := range steps {
		if s.Enabled {
			totalSec += s.DurationSec
		}
	}
	repeat := cfg.PickupRepeatRounds
	if repeat < 0 {
		repeat = 0
	}
	response.Success(c, PickupConfigView{Steps: steps, Repeat: repeat, TotalSec: totalSec * (repeat + 1)})
}

// persistTokens mirrors AccountHandler.ApplyOAuthCredentials semantics: atomic
// type + credentials + status=active, JSONB-key-merge extra (pickup info),
// clear runtime error, invalidate token caches.
func (h *ReauthorizeHandler) persistTokens(ctx context.Context, accountID int64, methodGroup, pickupRaw string, result reauthorize.OAuthResult) error {
	// Serialize the successful token commit with any in-flight 401 state
	// transition so an old response cannot quarantine the repaired account.
	unlock := service.AcquireOAuth401StateLock(accountID)
	defer unlock()

	account, err := h.admin().GetAccount(ctx, accountID)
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

	updated, err := h.admin().UpdateAccount(ctx, accountID, &service.UpdateAccountInput{
		Type:        service.AccountTypeOAuth,
		Credentials: creds,
		Status:      service.StatusActive,
	})
	if err != nil {
		return err
	}
	if len(extra) > 0 {
		if xerr := h.admin().UpdateAccountExtra(ctx, accountID, extra); xerr != nil {
			slog.Warn("reauthorize.update_extra_failed", "account_id", accountID, "err", xerr)
		}
	}
	if cleared, cerr := h.admin().ClearAccountError(ctx, accountID); cerr != nil {
		slog.Warn("reauthorize.clear_error_failed", "account_id", accountID, "err", cerr)
	} else if cleared != nil {
		updated = cleared
	}
	// 授权成功后自动恢复调度：账号可能因 401 处理 / 之前错误状态被置于 schedulable=false，
	// 授权成功即令牌恢复有效，重置 schedulable=true 让账号重新进入调度池。
	if sched, serr := h.admin().SetAccountSchedulable(ctx, accountID, true); serr != nil {
		slog.Warn("reauthorize.set_schedulable_failed", "account_id", accountID, "err", serr)
	} else if sched != nil {
		updated = sched
	}
	if h.invalidator() != nil && updated.IsOAuth() {
		if ierr := h.invalidator().InvalidateToken(ctx, updated); ierr != nil {
			slog.Warn("reauthorize.invalidate_token_failed", "account_id", accountID, "err", ierr)
		}
	}
	return nil
}

// ReauthorizeLog returns the persisted 授权日志 for an account.
// GET /api/v1/admin/accounts/:id/reauthorize-log
func (h *ReauthorizeHandler) ReauthorizeLog(c *gin.Context) {
	accountID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid account ID")
		return
	}
	response.Success(c, h.svc.Job(accountID))
}

// ---------------------------------------------------------------------------
// Pickup methods
// ---------------------------------------------------------------------------

// ListMethods returns the available 取件方式 grouped by 微软账号 / iCloud账号.
// GET /api/v1/admin/reauthorize/methods
func (h *ReauthorizeHandler) ListMethods(c *gin.Context) {
	response.Success(c, reauthorize.PickupMethods())
}

// ---------------------------------------------------------------------------
// Config
// ---------------------------------------------------------------------------

// GetConfig returns the global reauthorize config.
// GET /api/v1/admin/reauthorize/config
func (h *ReauthorizeHandler) GetConfig(c *gin.Context) {
	response.Success(c, h.svc.Config())
}

// UpdateConfigRequest allows partial updates; empty strings / zero values keep
// the previous settings unless the pointer fields are provided.
type UpdateConfigRequest struct {
	OAuthIssuer             *string `json:"oauth_issuer"`
	OAuthClientID           *string `json:"oauth_client_id"`
	OAuthRedirectURI        *string `json:"oauth_redirect_uri"`
	OTPTimeoutSec           *int    `json:"otp_timeout_sec"`
	PhonePoolMaxUsage       *int    `json:"phone_pool_max_usage"`
	PhoneCooldownSec        *int    `json:"phone_cooldown_sec"`
	AddPhoneMaxAttempts     *int    `json:"add_phone_max_attempts"`
	FailOnPhoneVerification *bool   `json:"fail_on_phone_verification"`
	PhonePoolText           *string `json:"phone_pool_text"`
	SMSActivateAPIURL       *string `json:"sms_activate_api_url"`
	SMSActivateAPIKey       *string `json:"sms_activate_api_key"`
	SMSActivateCountryID    *int    `json:"sms_activate_country_id"`
	SMSActivateOperatorID   *int    `json:"sms_activate_operator_id"`
	SMSAPIBaseURL           *string `json:"sms_api_base_url"`
	SMSAPIToken             *string `json:"sms_api_token"`
	SMSAPIAppID             *int    `json:"sms_api_app_id"`
	SMSAPIType              *int    `json:"sms_api_type"`
	SMSAPIExpiry            *int    `json:"sms_api_expiry"`
	SMSAPIBuyCount          *int    `json:"sms_api_buy_count"`
	SMSAPIMinBuyInterval    *int    `json:"sms_api_min_buy_interval_sec"`
	DefaultProxy            *string `json:"default_proxy"`
	RequestTimeoutSec       *int    `json:"request_timeout_sec"`
	AutoReauthConcurrency   *int    `json:"auto_reauth_concurrency"`
	OAuthPasswordLoginMode  *string `json:"oauth_password_login_mode"`
}

// UpdateConfig persists a partial config update.
// PUT /api/v1/admin/reauthorize/config
func (h *ReauthorizeHandler) UpdateConfig(c *gin.Context) {
	var req UpdateConfigRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	if req.AutoReauthConcurrency != nil && *req.AutoReauthConcurrency < 1 {
		response.BadRequest(c, "auto_reauth_concurrency must be >= 1")
		return
	}
	cfg, err := h.svc.UpdateConfig(func(v *reauthorize.Config) {
		if req.OAuthIssuer != nil {
			v.OAuthIssuer = *req.OAuthIssuer
		}
		if req.OAuthClientID != nil {
			v.OAuthClientID = *req.OAuthClientID
		}
		if req.OAuthRedirectURI != nil {
			v.OAuthRedirectURI = *req.OAuthRedirectURI
		}
		if req.OTPTimeoutSec != nil {
			v.OTPTimeoutSec = *req.OTPTimeoutSec
		}
		if req.PhonePoolMaxUsage != nil {
			v.PhonePoolMaxUsage = *req.PhonePoolMaxUsage
		}
		if req.PhoneCooldownSec != nil {
			v.PhoneCooldownSec = *req.PhoneCooldownSec
		}
		if req.AddPhoneMaxAttempts != nil {
			v.AddPhoneMaxAttempts = *req.AddPhoneMaxAttempts
		}
		if req.FailOnPhoneVerification != nil {
			v.FailOnPhoneVerification = *req.FailOnPhoneVerification
		}
		if req.PhonePoolText != nil {
			v.PhonePoolText = *req.PhonePoolText
		}
		if req.SMSActivateAPIURL != nil {
			v.SMSActivateAPIURL = *req.SMSActivateAPIURL
		}
		if req.SMSActivateAPIKey != nil {
			v.SMSActivateAPIKey = *req.SMSActivateAPIKey
		}
		if req.SMSActivateCountryID != nil {
			v.SMSActivateCountryID = *req.SMSActivateCountryID
		}
		if req.SMSActivateOperatorID != nil {
			v.SMSActivateOperatorID = *req.SMSActivateOperatorID
		}
		if req.SMSAPIBaseURL != nil {
			v.SMSAPIBaseURL = *req.SMSAPIBaseURL
		}
		if req.SMSAPIToken != nil {
			v.SMSAPIToken = *req.SMSAPIToken
		}
		if req.SMSAPIAppID != nil {
			v.SMSAPIAppID = *req.SMSAPIAppID
		}
		if req.SMSAPIType != nil {
			v.SMSAPIType = *req.SMSAPIType
		}
		if req.SMSAPIExpiry != nil {
			v.SMSAPIExpiry = *req.SMSAPIExpiry
		}
		if req.SMSAPIBuyCount != nil {
			v.SMSAPIBuyCount = *req.SMSAPIBuyCount
		}
		if req.SMSAPIMinBuyInterval != nil {
			v.SMSAPIMinBuyInterval = *req.SMSAPIMinBuyInterval
		}
		if req.DefaultProxy != nil {
			v.DefaultProxy = *req.DefaultProxy
		}
		if req.RequestTimeoutSec != nil {
			v.RequestTimeoutSec = *req.RequestTimeoutSec
		}
		if req.AutoReauthConcurrency != nil {
			v.AutoReauthConcurrency = *req.AutoReauthConcurrency
		}
		if req.OAuthPasswordLoginMode != nil {
			v.OAuthPasswordLoginMode = strings.TrimSpace(*req.OAuthPasswordLoginMode)
		}
	})
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	response.Success(c, cfg)
}

// ---------------------------------------------------------------------------
// Phone pool (手机管理)
// ---------------------------------------------------------------------------

// PhonePoolView is the aggregate state shown on the 手机管理 page.
type PhonePoolView struct {
	Config    reauthorize.Config         `json:"config"`
	PhonePool reauthorize.PhonePoolState `json:"phone_pool"`
}

// PhoneState returns config + pool for 手机管理.
// GET /api/v1/admin/reauthorize/phones
func (h *ReauthorizeHandler) PhoneState(c *gin.Context) {
	response.Success(c, PhonePoolView{
		Config:    h.svc.Config(),
		PhonePool: h.svc.PhoneState(),
	})
}

// ImportPhonesRequest carries the pool literal ("phone----sms_url" per line).
type ImportPhonesRequest struct {
	Text string `json:"text" binding:"required"`
}

// ImportPhones replaces the static pool from a text literal.
// POST /api/v1/admin/reauthorize/phones/import
func (h *ReauthorizeHandler) ImportPhones(c *gin.Context) {
	var req ImportPhonesRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	pool := h.svc.NewPhonePool()
	n, err := pool.ImportText(req.Text)
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}
	// persist the literal into config so future pools start with it too.
	_, _ = h.svc.UpdateConfig(func(v *reauthorize.Config) { v.PhonePoolText = req.Text })
	response.Success(c, map[string]any{"imported": n, "total": pool.Snapshot()})
}

// PhoneActionRequest defines the ban/unban/reset/clear actions.
type PhoneActionRequest struct {
	Phones []string `json:"phones"`
	Reason string   `json:"reason,omitempty"`
}

// PhoneAction applies ban/unban/reset/clear actions to the pool.
// POST /api/v1/admin/reauthorize/phones/action
func (h *ReauthorizeHandler) PhoneAction(c *gin.Context) {
	action := c.Query("action") // ban | unban | reset | clear-banned | clear-used | clear-all
	var req PhoneActionRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}
	pool := h.svc.NewPhonePool()
	var result map[string]any
	switch action {
	case "ban":
		if len(req.Phones) == 0 {
			response.BadRequest(c, "缺少 phones")
			return
		}
		for _, p := range req.Phones {
			_ = pool.BanPhone(p, req.Reason)
		}
		result = map[string]any{"banned": len(req.Phones)}
	case "unban":
		n, err := pool.UnbanPhone(req.Phones)
		if err != nil {
			response.ErrorFrom(c, err)
			return
		}
		result = map[string]any{"remaining_banned": n}
	case "reset":
		n, err := pool.ResetUsage(req.Phones)
		if err != nil {
			response.ErrorFrom(c, err)
			return
		}
		result = map[string]any{"remaining_used": n}
	case "clear-banned":
		n, err := pool.ClearBanned()
		if err != nil {
			response.ErrorFrom(c, err)
			return
		}
		result = map[string]any{"cleared_banned": n}
	case "clear-used":
		n, err := pool.ResetUsage(nil)
		if err != nil {
			response.ErrorFrom(c, err)
			return
		}
		result = map[string]any{"cleared_used": n}
	case "clear-all", "clear-pool":
		n, err := pool.ClearAll()
		if err != nil {
			response.ErrorFrom(c, err)
			return
		}
		// Keep the persisted source text in sync with the now-empty pool.
		if _, err := h.svc.UpdateConfig(func(v *reauthorize.Config) { v.PhonePoolText = "" }); err != nil {
			response.ErrorFrom(c, err)
			return
		}
		result = map[string]any{"cleared_phones": n}
	default:
		response.BadRequest(c, "未知 action: "+action)
		return
	}
	response.Success(c, result)
}
