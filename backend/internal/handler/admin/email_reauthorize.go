package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	openaiPkg "github.com/MACOS-DO/sub4api/internal/pkg/openai"
	"github.com/MACOS-DO/sub4api/internal/pkg/response"
	"github.com/MACOS-DO/sub4api/internal/reauthorize"
	"github.com/MACOS-DO/sub4api/internal/service"
	"github.com/gin-gonic/gin"
)

type emailReauthorizeOptions struct {
	Proxy   string
	Country string
}

type emailReauthorizeJob struct {
	rec *EmailRecord
}

// batchReauthorizeRequest holds the batch reauthorize request body
type batchReauthorizeRequest struct {
	EmailIDs    []int64 `json:"email_ids" binding:"required"`
	Concurrency int     `json:"concurrency"`
	Proxy       string  `json:"proxy"`
	Country     string  `json:"country"`
}

// ReauthorizeEmail handles single email record reauthorization
// POST /api/v1/admin/emails/:id/reauthorize
func (h *ReauthorizeHandler) ReauthorizeEmail(c *gin.Context) {
	idParam := c.Param("id")
	emailID, err := strconv.ParseInt(idParam, 10, 64)
	if err != nil {
		response.BadRequest(c, "invalid email ID: "+err.Error())
		return
	}

	ctx := c.Request.Context()

	// Find email record by ID
	rec, err := h.emails.FindEmailRecordByID(ctx, emailID)
	if err != nil {
		response.NotFound(c, err.Error())
		return
	}

	var req emailReauthorizeOptions
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		response.BadRequest(c, "invalid request: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Proxy) == "" {
		req.Proxy = strings.TrimSpace(c.Query("proxy"))
	}

	// Check if this email record is already being authorized
	if _, busy := h.active.LoadOrStore(emailID, struct{}{}); busy {
		response.BadRequest(c, "该邮箱已有进行中的授权任务")
		return
	}
	defer h.active.Delete(emailID)

	// Run the authorization flow (account is created afterwards on success)
	createdAcct, runErr := h.runEmailReauthorize(c, rec, req.Proxy, req)

	authStatus := "authorized"
	authErr := ""
	if runErr != nil {
		authStatus = "failed"
		authErr = runErr.Error()
	}
	if createdAcct != nil {
		authErr = "" // success message may be empty; keep created account info
	}

	// Update email auth status
	h.emails.UpdateEmailAuthStatus(ctx, emailID, authStatus, authErr)

	var createdID int64
	createdName := ""
	if createdAcct != nil {
		createdID = createdAcct.ID
		createdName = createdAcct.Name
	}
	out, _ := json.Marshal(map[string]any{
		"success":      runErr == nil,
		"message":      authErr,
		"account_id":   createdID,
		"account_name": createdName,
	})
	stream := &sseStream{c: c}
	stream.event("result", string(out))
}

// BatchReauthorizeEmails handles batch email reauthorization
// POST /api/v1/admin/emails/batch-reauthorize
func (h *ReauthorizeHandler) BatchReauthorizeEmails(c *gin.Context) {
	var req batchReauthorizeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "invalid request: "+err.Error())
		return
	}

	if len(req.EmailIDs) == 0 {
		response.BadRequest(c, "email_ids is required and cannot be empty")
		return
	}

	if req.Concurrency <= 0 {
		req.Concurrency = 3
	}
	if req.Concurrency > 10 {
		req.Concurrency = 10
	}

	ctx := c.Request.Context()
	stream := &sseStream{c: c}

	// Load email records (authorization runs first; accounts are created on success)
	var jobs []emailReauthorizeJob
	var skips []string

	for _, eid := range req.EmailIDs {
		rec, err := h.emails.FindEmailRecordByID(ctx, eid)
		if err != nil {
			skips = append(skips, fmt.Sprintf("#%d: %v", eid, err))
			continue
		}
		jobs = append(jobs, emailReauthorizeJob{rec: rec})
	}

	total := len(jobs)
	if total == 0 {
		emitToStream(stream, "error", "没有可处理的邮箱记录")
		if len(skips) > 0 {
			for _, skip := range skips {
				emitToStream(stream, "warn", "跳过: "+skip)
			}
		}
		out, _ := json.Marshal(map[string]any{
			"success":       false,
			"total":         0,
			"success_count": 0,
			"fail_count":    0,
			"message":       "没有可处理的邮箱记录",
		})
		stream.event("result", string(out))
		return
	}

	// Report skipped items
	if len(skips) > 0 {
		for _, skip := range skips {
			emitToStream(stream, "warn", "跳过: "+skip)
		}
	}

	allKyon888 := total > 0
	for _, j := range jobs {
		if j.rec.Type != emailTypeKyon888 {
			allKyon888 = false
			break
		}
	}
	if allKyon888 {
		h.runKyon888Batch(ctx, stream, jobs, emailReauthorizeOptions{
			Proxy:   req.Proxy,
			Country: req.Country,
		})
		return
	}

	emitToStream(stream, "info", fmt.Sprintf("开始批量授权，共 %d 个邮箱，并发数 %d", total, req.Concurrency))

	// Concurrency control
	var mu sync.Mutex
	successCount, failCount := 0, 0
	var wg sync.WaitGroup
	sem := make(chan struct{}, req.Concurrency)

	// Load proxy candidates: always populate the fallback pool so that even
	// when no explicit proxy is chosen, RunReauthorize can rotate through all
	// active proxies (mirrors the single-email flow).
	var proxyCandidates []string
	if allProxies, perr := h.admin().GetAllProxies(ctx); perr == nil {
		now := time.Now()
		for _, p := range allProxies {
			if p.IsActive() && !p.IsExpired(now) {
				u := p.URL()
				if u != "" && u != req.Proxy {
					proxyCandidates = append(proxyCandidates, u)
				}
			}
		}
	}

	for i, j := range jobs {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, j emailReauthorizeJob) {
			defer func() { <-sem; wg.Done() }()

			idx1 := idx + 1
			prefix := func(msg string) string {
				return fmt.Sprintf("[%d/%d] %s: %s", idx1, total, j.rec.Email, msg)
			}

			// Guard per email record
			if _, busy := h.active.LoadOrStore(j.rec.ID, struct{}{}); busy {
				mu.Lock()
				failCount++
				mu.Unlock()
				emitToStream(stream, "warn", prefix("该邮箱已有进行中的授权任务，跳过"))
				return
			}
			defer h.active.Delete(j.rec.ID)

			createdAcct, err := h.runEmailReauthorizeForBatch(ctx, stream, j.rec, req.Proxy, proxyCandidates, prefix, emailReauthorizeOptions{
				Proxy:   req.Proxy,
				Country: req.Country,
			})

			authStatus := "authorized"
			authErr := ""
			if err != nil {
				authStatus = "failed"
				authErr = err.Error()
				mu.Lock()
				failCount++
				mu.Unlock()
			} else {
				mu.Lock()
				successCount++
				mu.Unlock()
			}
			h.emails.UpdateEmailAuthStatus(ctx, j.rec.ID, authStatus, authErr)
			if createdAcct != nil {
				emitToStream(stream, "success", prefix(fmt.Sprintf("授权成功，已创建账号 %s 并导入账号管理", createdAcct.Name)))
			}
		}(i, j)
	}
	wg.Wait()

	emitToStream(stream, "info", fmt.Sprintf("批量授权完成，成功 %d，失败 %d，共 %d", successCount, failCount, total))
	out, _ := json.Marshal(map[string]any{
		"success":       failCount == 0,
		"total":         total,
		"success_count": successCount,
		"fail_count":    failCount,
	})
	stream.event("result", string(out))
}

func (h *ReauthorizeHandler) runKyon888Single(
	ctx context.Context,
	stream *sseStream,
	rec *EmailRecord,
	options emailReauthorizeOptions,
	emit func(string, string),
) (*service.Account, error) {
	if rec == nil {
		return nil, errors.New("kyon888 email record is nil")
	}
	if emit == nil {
		emit = func(level, message string) {
			emitToStream(stream, level, message)
		}
	}

	emit("info", "正在提交 kyon888 授权请求")
	result, providerErr := h.emails.authorizeKyon888(ctx, []string{rec.Email}, kyon888AuthorizeOptions{
		Country: options.Country,
	}, func(level, message string) {
		emit(level, message)
	})
	if result == nil {
		if providerErr == nil {
			providerErr = errors.New("kyon888 returned an empty result")
		}
		emit("error", "kyon888 授权失败: "+providerErr.Error())
		return nil, providerErr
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
		return nil, providerErr
	}
	if !credentials.hasAccessToken() {
		err := errors.New("kyon888 authorization completed but no access_token was returned or imported")
		_ = h.emails.UpdateKyon888AuthResult(ctx, rec.ID, "failed", err.Error(), result.BatchID, kyon888JobID(job), authRaw, credentials)
		emit("error", err.Error())
		return nil, err
	}

	emit("info", "kyon888 授权完成，正在导入 OpenAI OAuth 账号")
	account, err := h.createOpenAIAccountFromKyon888(ctx, rec, credentials)
	if err != nil {
		_ = h.emails.UpdateKyon888AuthResult(ctx, rec.ID, "failed", err.Error(), result.BatchID, kyon888JobID(job), authRaw, credentials)
		emit("error", "导入 OpenAI 账号失败: "+err.Error())
		return nil, err
	}
	if err := h.emails.UpdateKyon888AuthResult(ctx, rec.ID, "authorized", "", result.BatchID, kyon888JobID(job), authRaw, credentials); err != nil {
		emit("warn", "授权已完成，但邮箱记录状态保存失败: "+err.Error())
	}
	emit("success", fmt.Sprintf("授权成功，已导入账号 %s", account.Name))
	return account, nil
}

func (h *ReauthorizeHandler) runKyon888Batch(
	ctx context.Context,
	stream *sseStream,
	jobs []emailReauthorizeJob,
	options emailReauthorizeOptions,
) {
	emitToStream(stream, "info", fmt.Sprintf("开始批量 kyon888 授权，共 %d 个邮箱", len(jobs)))

	selected := make([]emailReauthorizeJob, 0, len(jobs))
	for _, job := range jobs {
		if _, busy := h.active.LoadOrStore(job.rec.ID, struct{}{}); busy {
			emitToStream(stream, "warn", fmt.Sprintf("%s: 该邮箱已有进行中的授权任务，跳过", job.rec.Email))
			_ = h.emails.UpdateEmailAuthStatus(ctx, job.rec.ID, "failed", "该邮箱已有进行中的授权任务")
			continue
		}
		selected = append(selected, job)
	}
	for _, job := range selected {
		defer h.active.Delete(job.rec.ID)
	}

	if len(selected) == 0 {
		stream.event("result", `{"success":false,"total":0,"success_count":0,"fail_count":0,"message":"没有可处理的邮箱记录"}`)
		return
	}

	emails := make([]string, 0, len(selected))
	for _, job := range selected {
		emails = append(emails, job.rec.Email)
	}
	result, providerErr := h.emails.authorizeKyon888(ctx, emails, kyon888AuthorizeOptions{
		Country: options.Country,
	}, func(level, message string) {
		emitToStream(stream, level, message)
	})

	successCount, failCount := 0, 0
	for index, item := range selected {
		job := firstKyon888JobForEmail(nil, item.rec.Email)
		if result != nil {
			job = firstKyon888JobForEmail(result.Jobs, item.rec.Email)
			if job == nil && index < len(result.Jobs) {
				job = &result.Jobs[index]
			}
			// Some provider versions only return summary counters. In that
			// case the terminal batch result applies to every submitted email.
			if job == nil && providerErr == nil {
				job = &kyon888JobResult{
					JobID:  "",
					Email:  item.rec.Email,
					Status: "ok",
					OK:     true,
					Raw:    result.Raw,
				}
			}
		}

		authRaw := json.RawMessage(nil)
		if result != nil {
			authRaw = result.Raw
		}
		if job != nil && len(job.Raw) > 0 {
			authRaw = job.Raw
		}
		credentials := kyon888CredentialsFromRecord(item.rec)
		if job != nil {
			credentials = mergeKyon888Credentials(job.Credentials, credentials)
		}
		credentials = enrichKyon888Credentials(credentials)

		itemPrefix := fmt.Sprintf("[%d/%d] %s", index+1, len(selected), item.rec.Email)
		if job == nil || !job.OK || kyon888StatusFailed(job.Status) {
			err := providerErr
			if err == nil && job != nil && job.Error != "" {
				err = errors.New(job.Error)
			}
			if err == nil {
				err = errors.New("kyon888 did not return a successful job result")
			}
			_ = h.emails.UpdateKyon888AuthResult(ctx, item.rec.ID, "failed", err.Error(), kyon888BatchID(result), kyon888JobID(job), authRaw, credentials)
			emitToStream(stream, "error", itemPrefix+": "+err.Error())
			failCount++
			continue
		}
		if providerErr != nil && !kyon888StatusSucceeded(job.Status) {
			_ = h.emails.UpdateKyon888AuthResult(ctx, item.rec.ID, "failed", providerErr.Error(), kyon888BatchID(result), kyon888JobID(job), authRaw, credentials)
			emitToStream(stream, "error", itemPrefix+": "+providerErr.Error())
			failCount++
			continue
		}
		if !credentials.hasAccessToken() {
			err := errors.New("授权完成但没有可用的 access_token")
			_ = h.emails.UpdateKyon888AuthResult(ctx, item.rec.ID, "failed", err.Error(), kyon888BatchID(result), kyon888JobID(job), authRaw, credentials)
			emitToStream(stream, "error", itemPrefix+": "+err.Error())
			failCount++
			continue
		}

		account, err := h.createOpenAIAccountFromKyon888(ctx, item.rec, credentials)
		if err != nil {
			_ = h.emails.UpdateKyon888AuthResult(ctx, item.rec.ID, "failed", err.Error(), kyon888BatchID(result), kyon888JobID(job), authRaw, credentials)
			emitToStream(stream, "error", itemPrefix+": 导入 OpenAI 账号失败: "+err.Error())
			failCount++
			continue
		}
		if err := h.emails.UpdateKyon888AuthResult(ctx, item.rec.ID, "authorized", "", kyon888BatchID(result), kyon888JobID(job), authRaw, credentials); err != nil {
			emitToStream(stream, "warn", itemPrefix+": 邮箱记录状态保存失败: "+err.Error())
		}
		emitToStream(stream, "success", itemPrefix+": 授权成功，已导入账号 "+account.Name)
		successCount++
	}

	emitToStream(stream, "info", fmt.Sprintf("kyon888 批量授权完成，成功 %d，失败 %d，共 %d", successCount, failCount, len(selected)))
	out, _ := json.Marshal(map[string]any{
		"success":       failCount == 0,
		"total":         len(selected),
		"success_count": successCount,
		"fail_count":    failCount,
		"batch_id":      kyon888BatchID(result),
	})
	stream.event("result", string(out))
}

func firstKyon888JobForEmail(jobs []kyon888JobResult, email string) *kyon888JobResult {
	email = strings.TrimSpace(strings.ToLower(email))
	for index := range jobs {
		if email != "" && strings.EqualFold(strings.TrimSpace(jobs[index].Email), email) {
			return &jobs[index]
		}
	}
	if len(jobs) == 1 {
		return &jobs[0]
	}
	return nil
}

func kyon888JobID(job *kyon888JobResult) string {
	if job == nil {
		return ""
	}
	return strings.TrimSpace(job.JobID)
}

func kyon888BatchID(result *kyon888BatchResult) string {
	if result == nil {
		return ""
	}
	return strings.TrimSpace(result.BatchID)
}

func enrichKyon888Credentials(credentials kyon888Credentials) kyon888Credentials {
	for _, token := range []string{credentials.IDToken, credentials.AccessToken} {
		if strings.TrimSpace(token) == "" {
			continue
		}
		claims, err := openaiPkg.DecodeIDToken(token)
		if err != nil {
			continue
		}
		if credentials.Email == "" {
			credentials.Email = strings.TrimSpace(claims.Email)
		}
		if claims.OpenAIAuth != nil && credentials.ChatGPTAccountID == "" {
			credentials.ChatGPTAccountID = strings.TrimSpace(claims.OpenAIAuth.ChatGPTAccountID)
		}
		if claims.OpenAIAuth != nil && credentials.OaiDID == "" {
			credentials.OaiDID = strings.TrimSpace(claims.OpenAIAuth.POID)
		}
	}
	return credentials
}

func (h *ReauthorizeHandler) createOpenAIAccountFromKyon888(
	ctx context.Context,
	rec *EmailRecord,
	credentials kyon888Credentials,
) (*service.Account, error) {
	credentials = enrichKyon888Credentials(credentials)
	email := strings.TrimSpace(credentials.Email)
	if email == "" && rec != nil {
		email = strings.TrimSpace(rec.Email)
	}
	if email == "" {
		return nil, errors.New("kyon888 authorization did not provide an email")
	}
	if !credentials.hasAccessToken() {
		return nil, errors.New("kyon888 authorization did not provide an access_token")
	}
	credentials.Email = email

	extra := buildKyon888AccountExtra(credentials, email)
	if err := service.ValidateOpenAILongContextBillingExtra(service.PlatformOpenAI, extra); err != nil {
		return nil, err
	}

	account, findErr := h.findOpenAIOAuthAccountByEmail(ctx, email)
	if findErr == nil && account != nil {
		unlock := service.AcquireOAuth401StateLock(account.ID)
		defer unlock()
		updated, err := h.admin().UpdateAccount(ctx, account.ID, &service.UpdateAccountInput{
			Type:        service.AccountTypeOAuth,
			Credentials: credentials.accountCredentials(),
			Status:      service.StatusActive,
		})
		if err != nil {
			return nil, err
		}
		if err := h.persistKyon888AccountState(ctx, updated, extra); err != nil {
			return nil, err
		}
		return updated, nil
	}

	account, err := h.admin().CreateAccount(ctx, &service.CreateAccountInput{
		Name:        email,
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Credentials: credentials.accountCredentials(),
		Extra:       extra,
		Concurrency: 1,
	})
	if err != nil {
		return nil, err
	}
	if err := h.persistKyon888AccountState(ctx, account, nil); err != nil {
		return nil, err
	}
	return account, nil
}

func (h *ReauthorizeHandler) persistKyon888AccountState(ctx context.Context, account *service.Account, extra map[string]any) error {
	if account == nil {
		return errors.New("kyon888 account is nil")
	}
	if len(extra) > 0 {
		if err := h.admin().UpdateAccountExtra(ctx, account.ID, extra); err != nil {
			return err
		}
	}
	if cleared, err := h.admin().ClearAccountError(ctx, account.ID); err != nil {
		return err
	} else if cleared != nil {
		*account = *cleared
	}
	if schedulable, err := h.admin().SetAccountSchedulable(ctx, account.ID, true); err != nil {
		return err
	} else if schedulable != nil {
		*account = *schedulable
	}
	if h.invalidator() != nil && account.IsOAuth() {
		if err := h.invalidator().InvalidateToken(ctx, account); err != nil {
			return err
		}
	}
	return nil
}

// Helper functions

// pickupGroupForMethod returns the pickup group for a method ID. "microsoft_auto"
// is a chain provider (not in the method registry) and maps to "microsoft".
func pickupGroupForMethod(methodID, fallback string) string {
	if methodID == "microsoft_auto" || methodID == "auto" {
		return "microsoft"
	}
	if methodID == reauthorize.MethodPasswordTOTP {
		return reauthorize.GroupPasswordTOTP
	}
	if m := reauthorize.PickupMethodByID(methodID); m != nil {
		return m.Group
	}
	return fallback
}

// runEmailReauthorize runs the authorization flow for a single email record.
// It does NOT require an existing account: the authorization runs first using
// the email record's pickup material, and on success an openai OAuth account is
// automatically created and imported into 账号管理.
func (h *ReauthorizeHandler) runEmailReauthorize(c *gin.Context, rec *EmailRecord, proxy string, options emailReauthorizeOptions) (*service.Account, error) {
	ctx := c.Request.Context()
	if rec.Type == emailTypeKyon888 {
		stream := &sseStream{c: c}
		return h.runKyon888Single(ctx, stream, rec, options, func(level, message string) {
			emitToStream(stream, level, message)
		})
	}

	methodID, pickupRaw, acCookie, acAuth := h.resolveFromEmailRecord(ctx, rec)
	if methodID != "microsoft_auto" && methodID != "auto" && methodID != reauthorize.MethodPasswordTOTP && reauthorize.PickupMethodByID(methodID) == nil {
		return nil, fmt.Errorf("不支持的授权方法: %s", methodID)
	}
	group := pickupGroupForMethod(methodID, "microsoft")

	info := reauthorize.ParsePickupInfo(group, pickupRaw)
	info.ACCookie = acCookie
	info.ACAuthorization = acAuth
	if info.Email == "" && rec.Email != "" {
		info.Email = rec.Email
	}

	// Build proxy list
	if proxy == "__none__" {
		proxy = ""
	}
	var proxyCandidates []string
	if allProxies, perr := h.admin().GetAllProxies(ctx); perr == nil {
		now := time.Now()
		for _, p := range allProxies {
			if p.IsActive() && !p.IsExpired(now) {
				u := p.URL()
				if u != "" && u != proxy {
					proxyCandidates = append(proxyCandidates, u)
				}
			}
		}
	}

	// Use email record ID as job identifier; RunReauthorize only uses it for
	// job logging, it does not require an existing account.
	jobID := rec.ID
	stream := &sseStream{c: c}

	h.svc.BeginJob(jobID, methodID)

	emit := func(level, message string) {
		h.svc.AppendLog(jobID, level, message)
		line, _ := json.Marshal(reauthorize.LogEntry{
			Time:    time.Now().Format(time.RFC3339),
			Level:   level,
			Message: message,
		})
		stream.event("log", string(line))
	}

	persist := func(result reauthorize.OAuthResult) error {
		acct, err := h.createOpenAIAccountFromResult(ctx, rec, group, result)
		if err != nil {
			return err
		}
		emit("success", fmt.Sprintf("授权成功，已创建账号 %s 并导入账号管理", acct.Name))
		return nil
	}

	// Run reauthorization
	err := h.svc.RunReauthorize(ctx, jobID, methodID, info, proxy, proxyCandidates, emit, persist)
	if err != nil {
		emit("error", "授权失败: "+err.Error())
		h.svc.EndJob(jobID, "failed", err.Error())
		return nil, err
	}

	h.svc.EndJob(jobID, "success", "")

	// Fetch the account created by persist (lookup by name == email)
	acct, err := h.findAccountByEmail(ctx, rec.Email)
	if err == nil {
		return acct, nil
	}

	// Fallback: persist succeeded but lookup failed (rare) — report success anyway.
	return nil, nil
}

// runEmailReauthorizeForBatch is the batch variant of runEmailReauthorize.
// It streams per-item logs with a prefixed message and returns the created account.
func (h *ReauthorizeHandler) runEmailReauthorizeForBatch(ctx context.Context, stream *sseStream, rec *EmailRecord, proxy string, proxyCandidates []string, prefix func(string) string, options emailReauthorizeOptions) (*service.Account, error) {
	if rec.Type == emailTypeKyon888 {
		return h.runKyon888Single(ctx, stream, rec, options, func(level, message string) {
			emitToStream(stream, level, prefix(message))
		})
	}

	methodID, pickupRaw, acCookie, acAuth := h.resolveFromEmailRecord(ctx, rec)
	if methodID != "microsoft_auto" && methodID != "auto" && methodID != reauthorize.MethodPasswordTOTP && reauthorize.PickupMethodByID(methodID) == nil {
		return nil, fmt.Errorf("不支持的授权方法: %s", methodID)
	}
	group := pickupGroupForMethod(methodID, "microsoft")

	info := reauthorize.ParsePickupInfo(group, pickupRaw)
	info.ACCookie = acCookie
	info.ACAuthorization = acAuth
	if info.Email == "" && rec.Email != "" {
		info.Email = rec.Email
	}

	if proxy == "__none__" {
		proxy = ""
	}

	jobID := rec.ID
	h.svc.BeginJob(jobID, methodID)

	emit := func(level, message string) {
		h.svc.AppendLog(jobID, level, message)
		line, _ := json.Marshal(reauthorize.LogEntry{
			Time:    time.Now().Format(time.RFC3339),
			Level:   level,
			Message: prefix(message),
		})
		stream.event("log", string(line))
	}

	persist := func(result reauthorize.OAuthResult) error {
		acct, err := h.createOpenAIAccountFromResult(ctx, rec, group, result)
		if err != nil {
			return err
		}
		emit("success", prefix(fmt.Sprintf("授权成功，已创建账号 %s 并导入账号管理", acct.Name)))
		return nil
	}

	err := h.svc.RunReauthorize(ctx, jobID, methodID, info, proxy, proxyCandidates, emit, persist)
	if err != nil {
		emit("error", prefix("授权失败: "+err.Error()))
		h.svc.EndJob(jobID, "failed", err.Error())
		return nil, err
	}

	h.svc.EndJob(jobID, "success", "")

	acct, err := h.findAccountByEmail(ctx, rec.Email)
	if err == nil {
		return acct, nil
	}
	return nil, nil
}

// createOpenAIAccountFromResult creates a new openai OAuth account from a
// successful authorization result and imports it into 账号管理. When an account
// with the same pickup email already exists, tokens are updated in place instead.
func (h *ReauthorizeHandler) createOpenAIAccountFromResult(ctx context.Context, rec *EmailRecord, methodGroup string, result reauthorize.OAuthResult) (*service.Account, error) {
	_, _, pickupRaw, _ := h.resolveFromEmailRecord(ctx, rec)

	// If an account for this email already exists, just persist tokens on it.
	if existing, err := h.findAccountByEmail(ctx, rec.Email); err == nil && existing != nil {
		return existing, h.persistTokens(ctx, existing.ID, methodGroup, pickupRaw, result)
	}

	name := strings.TrimSpace(rec.Email)
	if name == "" {
		name = "OpenAI OAuth Account"
	}

	creds := map[string]any{
		"access_token": result.AccessToken,
	}
	if result.RefreshToken != "" {
		creds["refresh_token"] = result.RefreshToken
	}
	if rec.Email != "" {
		creds["email"] = rec.Email
	}
	creds = service.SanitizeStoredCredentials(service.PlatformOpenAI, creds)

	extra := map[string]any{
		"email":                rec.Email,
		"pickup_method":        result.Extra["pickup_method"],
		"pickup_group":         methodGroup,
		"last_reauthorized_at": result.Extra["last_reauthorized_at"],
	}
	if pickupRaw != "" {
		extra["pickup_info"] = pickupRaw
	}
	if err := service.ValidateOpenAILongContextBillingExtra(service.PlatformOpenAI, extra); err != nil {
		return nil, err
	}

	acct, err := h.admin().CreateAccount(ctx, &service.CreateAccountInput{
		Name:        name,
		Platform:    service.PlatformOpenAI,
		Type:        service.AccountTypeOAuth,
		Credentials: creds,
		Extra:       extra,
		Concurrency: 1,
	})
	if err != nil {
		return nil, err
	}

	// Mirror persistTokens cleanup: clear any runtime error state.
	if cleared, cerr := h.admin().ClearAccountError(ctx, acct.ID); cerr == nil && cleared != nil {
		acct = cleared
	}
	return acct, nil
}

// findAccountByEmail searches for an account matching the given email
func (h *ReauthorizeHandler) findAccountByEmail(ctx context.Context, email string) (*service.Account, error) {
	email = strings.TrimSpace(strings.ToLower(email))
	if email == "" {
		return nil, fmt.Errorf("邮箱地址为空")
	}

	// Get ALL accounts (no search filter — search only matches name, not JSONB fields)
	accounts, err := h.admin().ListAccountsForSchedulerScoreFilter(ctx, "", "", "", "", 0, "")
	if err != nil {
		return nil, fmt.Errorf("查询账号失败: %v", err)
	}

	for i := range accounts {
		acct := &accounts[i]
		if accountMatchesEmail(acct, email) {
			return acct, nil
		}
	}

	return nil, fmt.Errorf("未找到与邮箱 %s 关联的账号", email)
}

// findOpenAIOAuthAccountByEmail is the kyon888-specific variant of the email
// lookup. A mailbox email can also appear on another provider account, or on
// an OpenAI API-key account; neither account should be mutated into OAuth.
func (h *ReauthorizeHandler) findOpenAIOAuthAccountByEmail(ctx context.Context, email string) (*service.Account, error) {
	email = strings.TrimSpace(strings.ToLower(email))
	if email == "" {
		return nil, fmt.Errorf("邮箱地址为空")
	}

	accounts, err := h.admin().ListAccountsForSchedulerScoreFilter(ctx, "", "", "", "", 0, "")
	if err != nil {
		return nil, fmt.Errorf("查询账号失败: %v", err)
	}

	for i := range accounts {
		acct := &accounts[i]
		if acct.Platform != service.PlatformOpenAI || !acct.IsOAuth() || acct.IsCredentialShadow() {
			continue
		}
		if accountMatchesEmail(acct, email) {
			return acct, nil
		}
	}

	return nil, fmt.Errorf("未找到与邮箱 %s 关联的 OpenAI 账号", email)
}

func accountMatchesEmail(acct *service.Account, email string) bool {
	if acct == nil {
		return false
	}
	email = strings.TrimSpace(strings.ToLower(email))
	if email == "" {
		return false
	}

	candidates := []string{strings.TrimSpace(strings.ToLower(acct.Name))}

	// Check pickup_info in Extra
	if pi, ok := acct.Extra["pickup_info"].(string); ok {
		if em := strings.TrimSpace(strings.ToLower(strings.Split(pi, "----")[0])); em != "" {
			candidates = append(candidates, em)
		}
	}

	// Check email in Extra
	if em, ok := acct.Extra["email"].(string); ok && strings.TrimSpace(em) != "" {
		candidates = append(candidates, strings.ToLower(strings.TrimSpace(em)))
	}

	// Check email in Credentials
	if em, ok := acct.Credentials["email"].(string); ok && strings.TrimSpace(em) != "" {
		candidates = append(candidates, strings.ToLower(strings.TrimSpace(em)))
	}

	for _, candidate := range candidates {
		if candidate == email {
			return true
		}
	}
	return false
}

// resolveFromEmailRecord extracts method ID, pickup raw, and AC credentials from email record
func (h *ReauthorizeHandler) resolveFromEmailRecord(ctx context.Context, rec *EmailRecord) (methodID, pickupRaw, acCookie, acAuth string) {
	switch rec.Type {
	case emailType2FA:
		methodID = reauthorize.MethodPasswordTOTP
		pickupRaw = strings.Join([]string{rec.Email, rec.Password, rec.TotpSecret}, "----")
	case emailTypeMicrosoft, emailTypeCamodel:
		methodID = "microsoft_auto"
		pickupRaw = microsoftPickupRaw(*rec)
	case emailTypeICloud:
		methodID = "icloud_show"
		pickupRaw = strings.Join([]string{rec.Email, rec.PickupAddress}, "----")
	case emailTypeAC:
		methodID = "ac_latest"
		raw := rec.ResultToken
		if rec.Email != "" {
			raw = strings.Join([]string{rec.Email, rec.ResultToken}, "----")
		}
		pickupRaw = raw
		acCookie, acAuth = h.emails.ACCredentials(ctx)
	}
	return
}

// emitToStream emits a log event to SSE stream
func emitToStream(stream *sseStream, level, message string) {
	line, _ := json.Marshal(reauthorize.LogEntry{
		Time:    time.Now().Format(time.RFC3339),
		Level:   level,
		Message: message,
	})
	stream.event("log", string(line))
}

// EmailManagementHandler extension methods

// FindEmailRecordByID finds an email record by ID
func (h *EmailManagementHandler) FindEmailRecordByID(ctx context.Context, id int64) (*EmailRecord, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	state, err := h.load(ctx)
	if err != nil {
		return nil, err
	}

	for i := range state.Items {
		if state.Items[i].ID == id {
			return &state.Items[i], nil
		}
	}

	return nil, fmt.Errorf("email record not found: %d", id)
}

// UpdateEmailAuthStatus updates the auth status of an email record
func (h *EmailManagementHandler) UpdateEmailAuthStatus(ctx context.Context, id int64, authStatus string, authErr string) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	state, err := h.load(ctx)
	if err != nil {
		return err
	}

	now := time.Now().UTC()
	for i := range state.Items {
		if state.Items[i].ID == id {
			state.Items[i].AuthStatus = authStatus
			state.Items[i].AuthError = authErr
			state.Items[i].AuthAt = &now
			state.Items[i].UpdatedAt = now
			return h.save(ctx, state)
		}
	}

	return fmt.Errorf("email record not found: %d", id)
}
