package reauthorize

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Job log (授权日志)
// ---------------------------------------------------------------------------

// LogEntry is one step in a reauthorize job's 授权日志.
type LogEntry struct {
	Time    string `json:"time"`
	Level   string `json:"level"` // info / warn / error / success / debug
	Message string `json:"message"`
}

// JobState is the persisted per-account authorization job (reauthorize_jobs.json).
type JobState struct {
	AccountID  int64      `json:"account_id"`
	Method     string     `json:"method"`
	StartedAt  string     `json:"started_at"`
	FinishedAt string     `json:"finished_at,omitempty"`
	Status     string     `json:"status"` // running / success / failed
	Error      string     `json:"error,omitempty"`
	Log        []LogEntry `json:"log"`
}

// OAuthResult is the outcome of a successful reauthorization run.
type OAuthResult struct {
	AccessToken  string
	RefreshToken string
	Extra        map[string]any
	TokenInfo    map[string]any
	ClientID     string
}

// ---------------------------------------------------------------------------
// Service — singleton orchestrator backed by the JSON stores
// ---------------------------------------------------------------------------

// Service owns the config / phone-pool / job-log stores and runs the
// reauthorization protocol.
type Service struct {
	cfg    *store[Config]
	phones *store[PhonePoolState]
	jobs   *store[map[int64]*JobState]
}

// NewService returns the shared service. It is safe for concurrent use.
func NewService() *Service {
	return &Service{
		cfg:    &store[Config]{path: dataFilePath("reauthorize_config.json"), data: DefaultConfig()},
		phones: &store[PhonePoolState]{path: dataFilePath("reauthorize_phones.json")},
		jobs:   &store[map[int64]*JobState]{path: dataFilePath("reauthorize_jobs.json"), data: map[int64]*JobState{}},
	}
}

// Config returns the current global config (defaults first run).
func (s *Service) Config() Config {
	cfg := s.cfg.snapshot()
	if cfg.AutoReauthConcurrency < 1 {
		cfg.AutoReauthConcurrency = DefaultAutoReauthConcurrency
	}
	return cfg
}

// UpdateConfig applies fn to the persisted config.
func (s *Service) UpdateConfig(fn func(*Config)) (Config, error) {
	return s.cfg.mutate(func(v *Config) {
		if v.AutoReauthConcurrency < 1 {
			v.AutoReauthConcurrency = DefaultAutoReauthConcurrency
		}
		fn(v)
		if v.AutoReauthConcurrency < 1 {
			v.AutoReauthConcurrency = DefaultAutoReauthConcurrency
		}
	})
}

// PhoneState returns the persisted phone-pool state for the UI.
func (s *Service) PhoneState() PhonePoolState {
	st := s.phones.snapshot().normalized()
	hydrateEntryUsage(&st)
	return st
}

// UpdatePhoneState applies fn to the persisted phone-pool state.
func (s *Service) UpdatePhoneState(fn func(*PhonePoolState)) (PhonePoolState, error) {
	return s.phones.mutate(fn)
}

// NewPhonePool builds a pool bound to the shared phone-pool store so live job
// allocations and the 手机管理 UI edits serialize on one lock/file.
func (s *Service) NewPhonePool() *PhonePool {
	cfg := s.Config()
	return &PhonePool{st: s.phones, sms: NewSMSActivateClient(cfg, nil), cfg: cfg}
}

// BeginJob records a running job for an account and returns the job id snapshot.
func (s *Service) BeginJob(accountID int64, method string) {
	now := time.Now().Format(time.RFC3339)
	_, _ = s.jobs.mutate(func(m *map[int64]*JobState) {
		if *m == nil {
			*m = map[int64]*JobState{}
		}
		(*m)[accountID] = &JobState{AccountID: accountID, Method: method, Status: "running", StartedAt: now}
	})
}

// AppendLog appends one line to the account's job log.
func (s *Service) AppendLog(accountID int64, level, message string) {
	_, _ = s.jobs.mutate(func(m *map[int64]*JobState) {
		if *m == nil {
			return
		}
		if job, ok := (*m)[accountID]; ok {
			job.Log = append(job.Log, LogEntry{Time: time.Now().Format(time.RFC3339), Level: level, Message: message})
		}
	})
}

// EndJob marks a job success/failed.
func (s *Service) EndJob(accountID int64, status, errMsg string) {
	now := time.Now().Format(time.RFC3339)
	_, _ = s.jobs.mutate(func(m *map[int64]*JobState) {
		if *m == nil {
			return
		}
		if job, ok := (*m)[accountID]; ok {
			job.Status = status
			job.FinishedAt = now
			job.Error = errMsg
		}
	})
}

// Job returns the persisted job state for an account (or an empty one).
func (s *Service) Job(accountID int64) JobState {
	v := s.jobs.snapshot()
	job, ok := v[accountID]
	if !ok {
		return JobState{AccountID: accountID, Status: "none"}
	}
	copied := *job
	copied.Log = append([]LogEntry(nil), job.Log...)
	return copied
}

// emitForJob returns an emit func that appends to the account job log.
func (s *Service) emitForJob(accountID int64) func(string, string) {
	return func(level, message string) {
		s.AppendLog(accountID, level, message)
	}
}

// ---------------------------------------------------------------------------
// Reauthorization protocol driver (7 steps) — ported from the codex agent's
// perform_codex_oauth_login_http for existing OpenAI OAuth accounts.
// ---------------------------------------------------------------------------

func s256(v string) string {
	sum := sha256.Sum256([]byte(v))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func maskEmail(email string) string {
	at := strings.Index(email, "@")
	if at < 0 {
		return email
	}
	if at <= 2 {
		return email[:at] + "***@" + email[at+1:]
	}
	return email[:3] + "***@" + email[at+1:]
}

func maskPhone(phone string) string {
	if len(phone) <= 4 {
		return "***"
	}
	return "***" + phone[len(phone)-4:]
}

// RunReauthorize drives the full auto-auth flow for an existing OpenAI OAuth
// account. method is a PickupMethod id; info holds the parsed per-account 取件
// 信息; proxy may be empty (default proxy from config). proxyCandidates is an
// optional list of fallback proxy URLs — when the primary proxy fails with a
// connection-level error, RunReauthorize rebuilds the client with the next
// candidate and retries the entire flow. emit streams log lines
// (levels: info/warn/error/success/debug). persist is called with the fresh
// tokens on success so the caller can update the account record.
func (s *Service) RunReauthorize(ctx context.Context, accountID int64, method string, info PickupInfo, proxy string, proxyCandidates []string, emit func(string, string), persist func(OAuthResult) error) error {
	cfg := s.Config()
	// proxy may be empty — caller is responsible for supplying the correct
	// proxy URL (from account config, IP management, etc.).  We only use
	// cfg.DefaultProxy as an absolute last resort when the caller passes ""
	// AND no other proxy was resolved upstream.
	if proxy == "" && cfg.DefaultProxy != "" {
		proxy = cfg.DefaultProxy
	}
	// Dedupe and prepend the primary proxy to candidates list.
	allProxies := buildProxyCandidates(proxy, proxyCandidates)

	if info.Email == "" && info.ResultToken == "" {
		return fmt.Errorf("取件信息缺少邮箱 (email)")
	}
	if method == MethodPasswordTOTP {
		if info.Email == "" || info.Password == "" || info.TotpSecret == "" {
			return fmt.Errorf("2FA 授权方式需要完整取件信息：email----password----BASE32密钥")
		}
		secret, err := NormalizeTotpSecret(info.TotpSecret)
		if err != nil {
			return err
		}
		info.TotpSecret = secret
	}

	return s.runReauthorizeWithProxyFallback(ctx, accountID, method, info, allProxies, 0, emit, persist)
}

// buildProxyCandidates deduplicates proxies and ensures the primary proxy is
// first in the list. Empty strings are stripped.
func buildProxyCandidates(primary string, extras []string) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	add(primary)
	for _, p := range extras {
		add(p)
	}
	return out
}

// isProxyConnectionError returns true when err looks like a proxy transport
// failure (connection refused, protocol mismatch, socks error, etc.) that
// could be resolved by switching to a different proxy.
func isProxyConnectionError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	patterns := []string{
		"unexpected protocol version",
		"socks connect tcp",
		"connection refused",
		"connect: connection refused",
		"i/o timeout",
		"dial tcp",
		"no such host",
		"proxy connect",
		"EOF",
		"reset by peer",
		"broken pipe",
		"connection reset",
	}
	for _, p := range patterns {
		if strings.Contains(msg, p) {
			return true
		}
	}
	return false
}

// isIPBlockedError returns true when the error indicates the current proxy /
// exit IP is blocked or rate-limited (Cloudflare challenge, HTTP 403/503/429),
// which should trigger switching to the next proxy candidate.
func isIPBlockedError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, p := range []string{
		"Cloudflare", "cloudflare", "挑战拦截", "HTTP 403", "HTTP 503", "HTTP 429",
		"风控", "被拦截", "blocked", "challenge",
	} {
		if strings.Contains(msg, p) {
			return true
		}
	}
	return false
}

// runReauthorizeWithProxyFallback is the internal recursive implementation.
// idx is the current proxy candidate to try.
func (s *Service) runReauthorizeWithProxyFallback(
	ctx context.Context,
	accountID int64,
	method string,
	info PickupInfo,
	allProxies []string,
	idx int,
	emit func(string, string),
	persist func(OAuthResult) error,
) error {
	if idx >= len(allProxies) {
		return fmt.Errorf("所有代理均不可用 (%d 个已尝试)", len(allProxies))
	}

	proxy := allProxies[idx]
	cfg := s.Config()
	deviceID := randomHex(32)
	client, err := NewOAuthClient(cfg, proxy, deviceID, func(f string, a ...any) {
		emit("debug", fmt.Sprintf(f, a...))
	})
	if err != nil {
		// Can't even create the client — skip to next proxy
		if idx+1 < len(allProxies) {
			emit("warn", fmt.Sprintf("[代理] 无法使用代理 %s (%v)，切换到下一个代理", proxy, err))
			return s.runReauthorizeWithProxyFallback(ctx, accountID, method, info, allProxies, idx+1, emit, persist)
		}
		return fmt.Errorf("初始化授权客户端失败: %v", err)
	}

	emit("info", fmt.Sprintf("开始重新授权 账号 #%d，取件方式=%s，代理=%s", accountID, method, orDash(proxy)))
	if len(allProxies) > 1 {
		emit("debug", fmt.Sprintf("[代理] 候选列表共 %d 个代理", len(allProxies)))
	}

	// 1/7 — bootstrap the authorize page (PKCE + codex flow params).
	emit("info", "[OAuth] 1/7 打开授权页 (authorize)")
	state := randomHex(16)
	codeVerifier := randomHex(64)
	codeChallenge := s256(codeVerifier)
	authorizeURL := cfg.OAuthIssuer + "/oauth/authorize?" + url.Values{
		"response_type":              {"code"},
		"client_id":                  {cfg.OAuthClientID},
		"redirect_uri":               {cfg.OAuthRedirectURI},
		"scope":                      {"openid profile email offline_access"},
		"state":                      {state},
		"code_challenge":             {codeChallenge},
		"code_challenge_method":      {"S256"},
		"prompt":                     {"login"},
		"id_token_add_organizations": {"true"},
		"codex_cli_simplified_flow":  {"true"},
	}.Encode()
	finalURL, err := client.authorize(ctx, authorizeURL)
	if err != nil {
		// Rotate proxy on connection errors OR when the exit IP is blocked /
		// rate-limited (Cloudflare challenge → 换 IP 重试).
		if (isProxyConnectionError(err) || isIPBlockedError(err)) && idx+1 < len(allProxies) {
			reason := "连接失败"
			if isIPBlockedError(err) {
				reason = "IP 被风控/拦截"
			}
			emit("warn", fmt.Sprintf("[代理] 代理 %s %s (%v)，切换到下一个代理", proxy, reason, err))
			return s.runReauthorizeWithProxyFallback(ctx, accountID, method, info, allProxies, idx+1, emit, persist)
		}
		return fmt.Errorf("授权页访问失败: %v", err)
	}

	// 2/7 — submit the account email.
	emit("info", fmt.Sprintf("[OAuth] 2/7 提交邮箱 %s", maskEmail(info.Email)))
	continueReferer := finalURL
	if !strings.HasPrefix(continueReferer, cfg.OAuthIssuer) {
		continueReferer = cfg.OAuthIssuer + "/log-in"
	}
	otpSendTS := time.Now()
	resp, raw, err := client.authorizeContinue(ctx, info.Email, continueReferer)
	if err != nil {
		if isIPBlockedError(err) && idx+1 < len(allProxies) {
			emit("warn", fmt.Sprintf("[代理] 邮箱提交时 IP 被风控/拦截 (%v)，切换到下一个代理", err))
			return s.runReauthorizeWithProxyFallback(ctx, accountID, method, info, allProxies, idx+1, emit, persist)
		}
		return classifyStepError("邮箱提交失败", 0, nil, err)
	}
	if resp.StatusCode == 400 && strings.Contains(string(raw), "invalid_auth_step") {
		emit("warn", "[OAuth] invalid_auth_step，重新 bootstrap 后重试一次")
		finalURL, err = client.authorize(ctx, authorizeURL)
		if err != nil {
			return fmt.Errorf("重新打开授权页失败: %v", err)
		}
		continueReferer = finalURL
		if !strings.HasPrefix(continueReferer, cfg.OAuthIssuer) {
			continueReferer = cfg.OAuthIssuer + "/log-in"
		}
		otpSendTS = time.Now()
		resp, raw, err = client.authorizeContinue(ctx, info.Email, continueReferer)
		if err != nil {
			return classifyStepError("邮箱提交失败(重试)", 0, nil, err)
		}
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("邮箱提交失败: %s", brief(raw))
	}
	continueData, ok := parseJSON(raw)
	if !ok {
		return fmt.Errorf("authorize/continue 响应解析失败: %s", brief(raw))
	}
	continueURL, pageType := authPageState(continueData)
	emit("info", fmt.Sprintf("[OAuth] 邮箱已识别 page=%s next=%s", orDash(pageType), trunc(continueURL, 140)))

	// 3/7 — password or direct OTP branch (service decides by account type).
	wantsPassword := pageType == "login_password" || strings.Contains(continueURL, "/log-in/password")
	wantsOTPDirectly := isEmailOTPPage(pageType, continueURL)

	needOAuthOTP := false
	if wantsOTPDirectly {
		emit("info", "[OAuth] 3/7 跳过 password（passwordless 账号，直接 OTP）")
		needOAuthOTP = true
	} else if wantsPassword {
		loginMode := passwordLoginMode(cfg)
		if method == MethodPasswordTOTP {
			loginMode = "password"
		}
		if loginMode == "email_otp" {
			// 直接邮箱验证码（passwordless）：不提交账号密码，改请求邮箱 OTP。
			emit("info", "[OAuth] 3/7 遇到密码页，按配置直接请求邮箱验证码（passwordless send-otp，不提交密码）")
			rp, rw, perr := client.passwordlessSendOTP(ctx, cfg.OAuthIssuer+"/log-in/password")
			if perr != nil {
				return classifyStepError("邮箱验证码请求失败", 0, nil, perr)
			}
			if rp.StatusCode != 200 {
				return fmt.Errorf("邮箱验证码请求失败: %s", brief(rw))
			}
			if pd, ok2 := parseJSON(rw); ok2 {
				u, p := authPageState(pd)
				if u != "" {
					continueURL = u
				}
				if p != "" {
					pageType = p
				}
			}
			otpSendTS = time.Now()
			emit("info", fmt.Sprintf("[OAuth] 邮箱验证码已发送 page=%s next=%s", orDash(pageType), trunc(continueURL, 140)))
			needOAuthOTP = isEmailOTPPage(pageType, continueURL)
			if !needOAuthOTP {
				return fmt.Errorf("passwordless/send-otp 未进入邮箱 OTP 页（page=%s），可能该账号需要密码登录", orDash(pageType))
			}
		} else {
			if info.Password == "" {
				return fmt.Errorf("账号需要密码登录，但取件信息缺少 password（微软取件串应为 email----password----clientid----token；2FA 格式应为 email----password----BASE32密钥）")
			}
			emit("info", "[OAuth] 3/7 提交密码")
			rp, rw, perr := client.passwordVerify(ctx, info.Password, cfg.OAuthIssuer+"/log-in/password")
			if perr != nil {
				return classifyStepError("密码校验失败", 0, nil, perr)
			}
			if rp.StatusCode != 200 {
				return fmt.Errorf("密码校验失败: %s", brief(rw))
			}
			var passwordPayload map[string]any
			if vd, ok2 := parseJSON(rw); ok2 {
				passwordPayload = vd
				u, p := authPageState(vd)
				if u != "" {
					continueURL = u
				}
				if p != "" {
					pageType = p
				}
			}
			emit("info", fmt.Sprintf("[OAuth] 密码通过 page=%s next=%s", orDash(pageType), trunc(continueURL, 140)))
			if isMFAChallenge(pageType, continueURL) {
				if passwordPayload == nil {
					return fmt.Errorf("2FA challenge 响应解析失败: %s", brief(rw))
				}
				outcome, merr := s.completeTotpMFA(ctx, client, info, passwordPayload, continueURL, emit)
				if merr != nil {
					return merr
				}
				continueURL = outcome.continueURL
				pageType = outcome.pageType
				emit("info", fmt.Sprintf("[OAuth] 2FA 通过 page=%s next=%s", orDash(pageType), trunc(continueURL, 140)))
			}
			needOAuthOTP = isEmailOTPPage(pageType, continueURL)
		}
	} else {
		emit("info", fmt.Sprintf("[OAuth] 3/7 服务端未要求密码或 OTP，直接进入同意阶段 page=%s", orDash(pageType)))
		needOAuthOTP = false
	}

	// 4/7 — email OTP.
	if needOAuthOTP {
		if method == MethodPasswordTOTP {
			return fmt.Errorf("2FA 授权方式进入邮箱 OTP 页，但导入格式只包含密码和 TOTP 密钥，无法自动读取邮箱验证码")
		}
		emit("info", fmt.Sprintf("[OAuth] 4/7 邮箱 OTP 验证（等待 %d 秒）", cfg.OTPTimeoutSec))
		client.clientAuthSessionDump(ctx, "/log-in")
		provider, perr := s.buildPickupProvider(method, info, proxy, emit)
		if perr != nil {
			return fmt.Errorf("取件方式初始化失败: %v", perr)
		}
		outcome, oerr := s.waitAndValidateOTP(ctx, client, provider, otpSendTS.Add(-30*time.Second), cfg.OAuthIssuer+"/email-verification", emit)
		if oerr != nil {
			return oerr
		}
		continueURL = outcome.continueURL
		pageType = outcome.pageType
		emit("info", fmt.Sprintf("[OAuth] OTP 验证通过 page=%s next=%s", orDash(pageType), trunc(continueURL, 140)))
	}

	// 5/7 — add-phone branch (when the account demands phone verification).
	newContinue, newPage, herr := s.handleAddPhone(ctx, client, continueURL, pageType, emit)
	if herr != nil {
		return herr
	}
	continueURL, pageType = newContinue, newPage

	// 6/7 — consent / workspace / org → authorization code.
	// Codex simplified flow lands on the consent page after OTP. That page does
	// not contain the code; the browser POSTs workspace/select, then GETs the
	// returned continue_url, which 302s through consent_challenge to callback?code=.
	code := ""
	consentURL := continueURL
	if consentURL != "" && strings.HasPrefix(consentURL, "/") {
		consentURL = cfg.OAuthIssuer + consentURL
	}
	if consentURL == "" && strings.Contains(pageType, "consent") {
		consentURL = cfg.OAuthIssuer + "/sign-in-with-chatgpt/codex/consent"
	}
	if consentURL != "" {
		code = extractCodeFromURL(consentURL)
	}
	consentHint := strings.Contains(consentURL, "consent") ||
		strings.Contains(consentURL, "sign-in-with-chatgpt") ||
		strings.Contains(consentURL, "workspace") ||
		strings.Contains(consentURL, "organization") ||
		strings.Contains(pageType, "consent") ||
		strings.Contains(pageType, "organization")
	if code == "" && consentHint {
		if consentURL == "" {
			consentURL = cfg.OAuthIssuer + "/sign-in-with-chatgpt/codex/consent"
		}
		emit("info", "[OAuth] 6/7 执行 workspace/org 选择")
		code = client.submitWorkspaceAndOrg(ctx, consentURL)
	}
	if code == "" && consentURL != "" && !consentHint {
		emit("info", "[OAuth] 5/7 跟随 continue_url 提取 code")
		code, _ = client.followForCode(ctx, consentURL, cfg.OAuthIssuer+"/email-verification")
	}
	if code == "" {
		fallback := cfg.OAuthIssuer + "/sign-in-with-chatgpt/codex/consent"
		if consentURL != fallback {
			emit("info", "[OAuth] 6/7 回退 consent 路径重试")
			code = client.submitWorkspaceAndOrg(ctx, fallback)
		}
		if code == "" && consentURL != "" {
			code, _ = client.followForCode(ctx, consentURL, cfg.OAuthIssuer+"/email-verification")
		}
	}
	if code == "" {
		return fmt.Errorf("未获取到 authorization code（可能账号需要额外验证，或代理 IP 被风控）")
	}

	// 7/7 — token exchange.
	emit("info", "[OAuth] 7/7 交换 access token")
	tokens, terr := client.tokenExchange(ctx, code, codeVerifier)
	if terr != nil {
		return terr
	}

	result := OAuthResult{
		AccessToken:  stringOrEmpty(tokens, "access_token"),
		RefreshToken: stringOrEmpty(tokens, "refresh_token"),
		TokenInfo:    tokens,
		ClientID:     cfg.OAuthClientID,
		Extra: map[string]any{
			"access_token":         stringOrEmpty(tokens, "access_token"),
			"refresh_token":        stringOrEmpty(tokens, "refresh_token"),
			"last_reauthorized_at": time.Now().Format(time.RFC3339),
			"pickup_method":        method,
		},
	}
	emit("success", "[OAuth] 授权成功，token 已更新")
	if persist != nil {
		if perr := persist(result); perr != nil {
			return fmt.Errorf("授权成功但保存账号失败: %v", perr)
		}
	}
	return nil
}

type otpOutcome struct {
	continueURL string
	pageType    string
}

func authPageState(data map[string]any) (string, string) {
	if data == nil {
		return "", ""
	}
	continueURL := stringOrEmpty(data, "continue_url")
	pageType := ""
	if pg, ok := data["page"].(map[string]any); ok {
		pageType = stringOrEmpty(pg, "type")
	}
	return continueURL, pageType
}

func isEmailOTPPage(pageType, continueURL string) bool {
	return pageType == "email_otp_verification" ||
		strings.Contains(continueURL, "/email-verification") ||
		strings.Contains(continueURL, "email-otp")
}

func isMFAChallenge(pageType, continueURL string) bool {
	if pageType == "mfa_challenge" {
		return true
	}
	if continueURL == "" {
		return false
	}
	parsed, err := url.Parse(continueURL)
	if err == nil && strings.HasPrefix(parsed.Path, "/mfa-challenge/") {
		return true
	}
	return strings.Contains(continueURL, "/mfa-challenge/")
}

func pickTotpFactorID(payload map[string]any) string {
	session, _ := payload["oai-client-auth-session"].(map[string]any)
	if session == nil {
		return ""
	}
	for _, key := range []string{"mfa_challenge_factors", "mfa_factors"} {
		factors, _ := session[key].([]any)
		for _, item := range factors {
			factor, _ := item.(map[string]any)
			if factor == nil {
				continue
			}
			if stringOrEmpty(factor, "factor_type") != "totp" {
				continue
			}
			if id := stringOrEmpty(factor, "id"); id != "" {
				return id
			}
		}
	}
	return ""
}

func oauthReferer(issuer, rawURL, fallbackPath string) string {
	value := strings.TrimSpace(rawURL)
	if value == "" {
		value = fallbackPath
	}
	if value == "" {
		return issuer
	}
	if strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://") {
		return value
	}
	if strings.HasPrefix(value, "/") {
		return issuer + value
	}
	return issuer + "/" + strings.TrimLeft(value, "/")
}

func (s *Service) completeTotpMFA(ctx context.Context, client *OAuthClient, info PickupInfo, payload map[string]any, referer string, emit func(string, string)) (otpOutcome, error) {
	if strings.TrimSpace(info.TotpSecret) == "" {
		return otpOutcome{}, fmt.Errorf("账号需要 2FA，但未配置 Base32 二步验证密钥")
	}
	factorID := pickTotpFactorID(payload)
	if factorID == "" {
		return otpOutcome{}, fmt.Errorf("账号需要 2FA，但响应中没有 TOTP factor ID")
	}

	challengeReferer := oauthReferer(client.Issuer, referer, "/mfa-challenge/"+factorID)
	emit("info", "[OAuth] 4/7 自动完成 TOTP 2FA")
	rp, rw, err := client.mfaIssueChallenge(ctx, factorID, challengeReferer)
	if err != nil {
		return otpOutcome{}, classifyStepError("2FA challenge 请求失败", 0, nil, err)
	}
	if rp.StatusCode != 200 {
		return otpOutcome{}, fmt.Errorf("2FA challenge 请求失败: %s", brief(rw))
	}

	verifyReferer := oauthReferer(client.Issuer, stringOrEmpty(payload, "continue_url"), "/mfa-challenge/"+factorID)
	codes := make([]string, 0, 3)
	seen := map[string]bool{}
	now := time.Now()
	for _, ts := range []time.Time{now, now.Add(-30 * time.Second), now.Add(30 * time.Second)} {
		code, err := GenerateTotpCode(info.TotpSecret, ts)
		if err != nil {
			return otpOutcome{}, err
		}
		if !seen[code] {
			seen[code] = true
			codes = append(codes, code)
		}
	}

	var lastErr error
	for _, code := range codes {
		rp, rw, err = client.mfaVerify(ctx, factorID, code, verifyReferer)
		if err != nil {
			lastErr = classifyStepError("2FA 验证失败", 0, nil, err)
			continue
		}
		if rp.StatusCode != 200 {
			lastErr = fmt.Errorf("2FA 验证失败: %s", brief(rw))
			continue
		}
		data, ok := parseJSON(rw)
		if !ok {
			return otpOutcome{}, fmt.Errorf("2FA 验证响应解析失败: %s", brief(rw))
		}
		continueURL, pageType := authPageState(data)
		emit("success", "[OAuth] TOTP 2FA 验证通过")
		return otpOutcome{continueURL: continueURL, pageType: pageType}, nil
	}
	if lastErr != nil {
		return otpOutcome{}, lastErr
	}
	return otpOutcome{}, fmt.Errorf("2FA 验证失败")
}

// buildPickupProvider resolves the provider for a method id. "microsoft_auto"
// builds the configured 取件轮询链 (Nerver → 寻游 → Graph, 每段 20s，单轮 60s，
// 超时后整轮重复)。
func (s *Service) buildPickupProvider(method string, info PickupInfo, proxy string, emit func(string, string)) (PickupProvider, error) {
	cfg := s.Config()
	switch method {
	case "microsoft_auto", "auto":
		rounds := 1 + cfg.PickupRepeatRounds
		if rounds < 1 {
			rounds = 1
		}
		logf := func(f string, a ...any) { emit("info", fmt.Sprintf(f, a...)) }
		return NewChainProvider(cfg, info, proxy, rounds, logf), nil
	default:
		return NewPickupProvider(method, info, proxy)
	}
}

// waitAndValidateOTP polls the mailbox and validates candidate codes until one
// passes (codex OTP loop port: tried_codes + net_retry + 120s deadline).
func (s *Service) waitAndValidateOTP(ctx context.Context, client *OAuthClient, provider PickupProvider, since time.Time, referer string, emit func(string, string)) (otpOutcome, error) {
	cfg := s.Config()
	deadline := time.Now().Add(time.Duration(cfg.OTPTimeoutSec) * time.Second)
	tried := map[string]bool{}
	netRetry := map[string]int{}
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return otpOutcome{}, err
		}
		mails, err := provider.FetchMails(ctx, since)
		var candidates []string
		if err != nil {
			emit("warn", fmt.Sprintf("[取件] 拉取邮件失败: %v", err))
		} else {
			seenCode := map[string]bool{}
			for _, m := range mails {
				if !since.IsZero() && !m.ReceivedAt.IsZero() && m.ReceivedAt.Before(since) {
					continue
				}
				if !isOpenAIMail(m) {
					continue
				}
				body := m.Subject + "\n" + m.Body
				if code := ExtractVerificationCode(body); code != "" && !seenCode[code] {
					seenCode[code] = true
					candidates = append(candidates, code)
				}
			}
		}
		for _, code := range candidates {
			if tried[code] {
				continue
			}
			if netRetry[code] >= 3 {
				tried[code] = true
				continue
			}
			resp, raw, verr := client.emailOTPValidate(ctx, code, referer)
			if verr != nil {
				netRetry[code]++
				continue
			}
			tried[code] = true
			if resp.StatusCode == 200 {
				out := otpOutcome{}
				if data, ok := parseJSON(raw); ok {
					out.continueURL = stringOrEmpty(data, "continue_url")
					if p2, ok3 := data["page"].(map[string]any); ok3 {
						out.pageType = stringOrEmpty(p2, "type")
					}
				}
				emit("info", fmt.Sprintf("[OAuth] 验证码 %s 校验通过", code))
				return out, nil
			}
			if resp.StatusCode == 401 {
				client.clientAuthSessionDump(ctx, "/log-in")
			}
			emit("warn", fmt.Sprintf("[OAuth] 验证码 %s 校验失败 (%d)", code, resp.StatusCode))
		}
		select {
		case <-ctx.Done():
			return otpOutcome{}, ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return otpOutcome{}, fmt.Errorf("邮箱 OTP 验证超时（%d 秒内未收到/校验通过验证码，请检查取件信息与账号邮箱）", cfg.OTPTimeoutSec)
}

// handleAddPhone drives the add-phone + SMS 接码 branch (5/7). Returns the
// updated continue_url/page_type (possibly unchanged) when not required.
func (s *Service) handleAddPhone(ctx context.Context, client *OAuthClient, continueURL, pageType string, emit func(string, string)) (string, string, error) {
	cfg := s.Config()
	requiresPhone := strings.Contains(continueURL, "add-phone") ||
		pageType == "add_phone" ||
		pageType == "add_phone_verification" ||
		strings.Contains(continueURL, "/phone-verification") ||
		strings.Contains(continueURL, "phone")
	if !requiresPhone {
		return continueURL, pageType, nil
	}
	if cfg.FailOnPhoneVerification {
		return "", "", fmt.Errorf("当前登录需要手机号验证，且配置 fail_on_phone_verification=true（可在 手机管理 页关闭后重试）")
	}

	emit("warn", "[OAuth] 5/7 当前登录需要手机号验证，尝试自动接码")
	pool := s.NewPhonePool()
	sms := NewSMSActivateClient(cfg, nil)
	attempts := cfg.AddPhoneMaxAttempts
	if attempts <= 0 {
		attempts = 3
	}
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", "", err
		}
		entry, err := pool.Allocate(ctx)
		if err != nil {
			emit("error", fmt.Sprintf("[手机池] 分配号码失败: %v", err))
			return "", "", err
		}
		ok, sendContinue, sendErr := client.addPhoneSend(ctx, entry.Phone, continueURL)
		if !ok {
			kind := classifyPhoneError(sendErr)
			pool.MarkResult(entry.Phone, false, sendErr)
			em := fmt.Sprintf("[OAuth] 给号码 %s 下发短信失败 (%s): %s", maskPhone(entry.Phone), kind, brief([]byte(sendErr)))
			emit("warn", em)
			lastErr = fmt.Errorf("下发短信失败 (%s)", kind)
			if kind == "phone_rate_limited" {
				return "", "", fmt.Errorf("OpenAI 对号码 %s 48h 限流，已自动禁用该号码，请稍后再试或更换号码池", maskPhone(entry.Phone))
			}
			continue
		}
		verifyReferer := sendContinue
		if verifyReferer == "" {
			verifyReferer = client.Issuer + "/phone-verification"
		}
		client.openAuthPage(ctx, verifyReferer, continueURL)
		emit("info", fmt.Sprintf("[OAuth] 短信已发送到号码 %s，等待接码…", maskPhone(entry.Phone)))

		smsCode := ""
		if entry.SMSURL != "" {
			smsCode, _ = pool.PollSMSCode(ctx, entry.SMSURL, time.Now(), time.Duration(cfg.OTPTimeoutSec)*time.Second)
		} else if entry.FromAPI && entry.OrderID != "" {
			smsCode, _ = sms.GetSMSCodeFromSMSActivate(ctx, entry.OrderID, time.Duration(cfg.OTPTimeoutSec)*time.Second)
		}
		if smsCode == "" {
			pool.MarkResult(entry.Phone, false, "sms_timeout")
			emit("warn", fmt.Sprintf("[OAuth] 接码超时（号码 %s），尝试更换号码", maskPhone(entry.Phone)))
			lastErr = fmt.Errorf("接码超时")
			continue
		}
		emit("info", fmt.Sprintf("[OAuth] 收到短信验证码（号码 %s）", maskPhone(entry.Phone)))

		ok2, cont, verr := client.phoneOTPValidate(ctx, smsCode, entry.Phone, verifyReferer)
		if ok2 {
			pool.MarkResult(entry.Phone, true, "")
			client.clientAuthSessionDump(ctx, "/phone-verification")
			if cont != "" {
				continueURL = cont
			}
			emit("success", "[OAuth] 手机号验证通过（号码已计入使用次数）")
			if pageType == "add_phone" || pageType == "add_phone_verification" || pageType == "" {
				pageType = "sign_in_with_chatgpt_codex_consent"
			}
			return continueURL, pageType, nil
		}
		pool.MarkResult(entry.Phone, false, verr)
		emit("warn", fmt.Sprintf("[OAuth] 手机验证码校验失败: %s", brief([]byte(verr))))
		if entry.OrderID != "" {
			sms.SmsActivateSettle(ctx, entry.OrderID, false)
		}
		lastErr = fmt.Errorf("手机验证码校验失败")
	}
	return "", "", fmt.Errorf("手机号验证失败（已尝试 %d 个号码，最后错误: %v）", attempts, lastErr)
}

// classifyStepError turns a transport error into a friendly message.
func classifyStepError(step string, statusCode int, raw []byte, err error) error {
	if statusCode != 0 {
		return fmt.Errorf("%s: %d %s", step, statusCode, brief(raw))
	}
	return fmt.Errorf("%s: %v", step, err)
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// passwordLoginMode returns the effective "遇到密码时" behavior with the
// persisted default for existing config files that predate the field.
// "email" / "passwordless" are accepted aliases of "email_otp".
func passwordLoginMode(cfg Config) string {
	switch cfg.OAuthPasswordLoginMode {
	case "email", "passwordless":
		return "email_otp"
	case "password":
		return "password"
	default:
		return "email_otp"
	}
}
