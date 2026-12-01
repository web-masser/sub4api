package reauthorize

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// OAuthClient: a browser-like HTTP session against auth.openai.com, including
// cookie jar, proxy, device fingerprint headers and the sentinel v2 token
// building calls. Ported from the codex 注册机 ChatGPTRegister agent.
// ---------------------------------------------------------------------------

// OAuthClient carries one authorization session.
type OAuthClient struct {
	followClient   *http.Client
	noFollowClient *http.Client
	jar            *cookiejar.Jar

	Issuer      string
	ClientID    string
	RedirectURI string
	UA          string
	SecCHUA     string
	DeviceID    string
	logf        func(string, ...any)
	// authSession is the latest oai-client-auth-session object from an API JSON
	// body. Cookie decoding is a fallback; live login-web keeps this in the
	// email-otp/validate response and uses it for workspace/select.
	authSession map[string]any
}

// NewOAuthClient builds a client for one authorization run. proxy may be empty
// (direct) or "host:port[:user:pass]" / a full URL.
func NewOAuthClient(cfg Config, proxy, deviceID string, logf func(string, ...any)) (*OAuthClient, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if proxy != "" {
		pu, err := normalizeProxyURL(proxy)
		if err != nil {
			return nil, fmt.Errorf("proxy 格式无效: %v", err)
		}
		transport.Proxy = http.ProxyURL(pu)
	}
	mk := func(checkRedirect func(*http.Request, []*http.Request) error) *http.Client {
		return &http.Client{Transport: transport, Jar: jar, Timeout: 60 * time.Second, CheckRedirect: checkRedirect}
	}
	noFollow := mk(func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse })
	follow := mk(nil)
	ua := "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	c := &OAuthClient{
		followClient:   follow,
		noFollowClient: noFollow,
		jar:            jar,
		Issuer:         cfg.OAuthIssuer,
		ClientID:       cfg.OAuthClientID,
		RedirectURI:    cfg.OAuthRedirectURI,
		UA:             ua,
		SecCHUA:        `"Google Chrome";v="131", "Chromium";v="131", "Not_A Brand";v="24"`,
		DeviceID:       deviceID,
		logf:           logf,
	}
	// force oai-did on both host forms (codex sets both)
	for _, host := range []string{"auth.openai.com", ".auth.openai.com"} {
		c.jar.SetCookies(&url.URL{Scheme: "https", Host: host}, []*http.Cookie{{Name: "oai-did", Value: deviceID, Domain: host, Path: "/"}})
	}
	return c, nil
}

func (c *OAuthClient) log(format string, args ...any) {
	c.logf(format, args...)
}

// traceHeaders mirrors codex _make_trace_headers (Datadog RUM tracing).
func traceHeaders() map[string]string {
	randBig := func() *big.Int {
		n, _ := rand.Int(rand.Reader, big.NewInt(999999999999999999))
		return n
	}
	tp := fmt.Sprintf("00-%032x-%016x-01", randomIntBytes(), randBig().Uint64())
	return map[string]string{
		"traceparent":                 tp,
		"tracestate":                  "dd=s:1;o:rum",
		"x-datadog-origin":            "rum",
		"x-datadog-sampling-priority": "1",
		"x-datadog-trace-id":          randBig().String(),
		"x-datadog-parent-id":         randBig().String(),
	}
}

func randomIntBytes() [16]byte {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return b
}

// oauthJSONHeaders mirrors codex _oauth_json_headers.
func oauthJSONHeaders(referer string, c *OAuthClient) map[string]string {
	h := map[string]string{
		"Accept":        "application/json",
		"Content-Type":  "application/json",
		"Origin":        c.Issuer,
		"Referer":       referer,
		"User-Agent":    c.UA,
		"oai-device-id": c.DeviceID,
	}
	for k, v := range traceHeaders() {
		h[k] = v
	}
	return h
}

// authJSONHeaders mirrors codex _auth_api_json_headers (Sec-Fetch-* set used by
// add-phone / phone-otp / client_auth_session_dump).
func authJSONHeaders(refererPath string, c *OAuthClient) map[string]string {
	ref := refererPath
	if !strings.HasPrefix(ref, "http") {
		ref = c.Issuer + ref
	}
	h := map[string]string{
		"Content-Type":       "application/json",
		"Accept":             "application/json",
		"Referer":            ref,
		"Origin":             c.Issuer,
		"User-Agent":         c.UA,
		"oai-device-id":      c.DeviceID,
		"sec-ch-ua":          c.SecCHUA,
		"sec-ch-ua-mobile":   "?0",
		"sec-ch-ua-platform": `"Windows"`,
		"sec-fetch-site":     "same-origin",
		"sec-fetch-mode":     "cors",
		"sec-fetch-dest":     "empty",
		"Accept-Language":    "en-US,en;q=0.9",
	}
	return h
}

// do sends a request; follow=true lets redirects resolve, otherwise the raw
// 3xx response is returned (http.ErrUseLastResponse).
func (c *OAuthClient) do(req *http.Request, follow bool) (*http.Response, []byte, error) {
	resp, err := c.doResp(req, follow)
	if err != nil {
		return nil, nil, err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	resp.Body.Close()
	return resp, raw, nil
}

func (c *OAuthClient) doResp(req *http.Request, follow bool) (*http.Response, error) {
	if follow {
		return c.followClient.Do(req)
	}
	return c.noFollowClient.Do(req)
}

func (c *OAuthClient) get(ctx context.Context, rawURL string, headers map[string]string, follow bool) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return c.do(req, follow)
}

func (c *OAuthClient) postJSON(ctx context.Context, rawURL string, headers map[string]string, body any, follow bool) (*http.Response, []byte, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, strings.NewReader(string(raw)))
	if err != nil {
		return nil, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return c.do(req, follow)
}

func (c *OAuthClient) postForm(ctx context.Context, rawURL string, headers map[string]string, form url.Values, follow bool) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, nil, err
	}
	if _, ok := headers["Content-Type"]; !ok {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return c.do(req, follow)
}

func parseJSON(raw []byte) (map[string]any, bool) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, false
	}
	return m, true
}

// extractCodeFromURL mirrors codex _extract_code_from_url.
func extractCodeFromURL(rawURL string) string {
	if !strings.Contains(rawURL, "code=") {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Query().Get("code")
}

// ---------------------------------------------------------------------------
// Sentinel v2 token
// ---------------------------------------------------------------------------

// fetchSentinelChallenge POSTs the requirements token (codex fetch_sentinel_challenge).
func (c *OAuthClient) fetchSentinelChallenge(ctx context.Context, sdk *sentinelSDK, flow string) (map[string]any, bool) {
	pInitial := sdk.requirementsToken()
	body := map[string]any{"p": pInitial, "id": c.DeviceID, "flow": flow}
	headers := map[string]string{
		"Content-Type":       "text/plain;charset=UTF-8",
		"Referer":            sentinelFrameURL,
		"Origin":             "https://sentinel.openai.com",
		"User-Agent":         c.UA,
		"sec-ch-ua":          c.SecCHUA,
		"sec-ch-ua-mobile":   "?0",
		"sec-ch-ua-platform": `"Windows"`,
	}
	raw, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sentinelReqURL, strings.NewReader(string(raw)))
	if err != nil {
		return nil, false
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, respRaw, err := c.do(req, false)
	if err != nil {
		c.log("[sentinel/req] 网络异常 flow=%s: %v", flow, err)
		return nil, false
	}
	if resp.StatusCode != 200 {
		c.log("[sentinel/req] HTTP %d flow=%s body=%s", resp.StatusCode, flow, brief(respRaw))
		return nil, false
	}
	var m map[string]any
	if err := json.Unmarshal(respRaw, &m); err != nil {
		c.log("[sentinel/req] JSON 解析失败 flow=%s: %v", flow, err)
		return nil, false
	}
	m["__p_initial__"] = pInitial
	return m, true
}

// buildSentinelToken returns the openai-sentinel-token JSON string for a flow.
func (c *OAuthClient) buildSentinelToken(ctx context.Context, flow string) (string, error) {
	sdk := newSentinelSDK(&sentinelSession{DeviceID: c.DeviceID, UserAgent: c.UA})
	challenge, ok := c.fetchSentinelChallenge(ctx, sdk, flow)
	if !ok {
		return "", fmt.Errorf("sentinel challenge 获取失败 (flow=%s) — 通常是代理到 sentinel.openai.com 被阻断或 IP 被风控", flow)
	}
	cValue, _ := challenge["token"].(string)
	if cValue == "" {
		return "", fmt.Errorf("sentinel challenge 缺少 token (flow=%s)", flow)
	}

	turnstile, _ := challenge["turnstile"].(map[string]any)
	pow, _ := challenge["proofofwork"].(map[string]any)

	tValue := ""
	if required, _ := turnstile["required"].(bool); required {
		if dx, _ := turnstile["dx"].(string); dx != "" {
			c.log("[sentinel_v2] flow=%s turnstile.required 但当前未内置 turnstile 求解器，t 置空继续（重新授权流程通常不触发）", flow)
		}
	}

	pValue := ""
	powRequired := false
	if v, ok := pow["required"].(bool); ok {
		powRequired = v
	}
	seed, _ := pow["seed"].(string)
	difficulty, _ := pow["difficulty"].(string)
	pValue = sdk.enforcementToken(powRequired, seed, difficulty)

	tokenObj := map[string]any{
		"p":    pValue,
		"t":    tValue,
		"c":    cValue,
		"id":   c.DeviceID,
		"flow": flow,
	}
	tokenRaw, _ := json.Marshal(tokenObj)
	return string(tokenRaw), nil
}

// genRequestSentinel builds + attaches a sentinel token for flows that need one.
func (c *OAuthClient) genRequestSentinel(ctx context.Context, flow string, headers map[string]string) error {
	tok, err := c.buildSentinelToken(ctx, flow)
	if err != nil {
		return err
	}
	headers["openai-sentinel-token"] = tok
	return nil
}

// ---------------------------------------------------------------------------
// 7-step protocol primitives (ported from perform_codex_oauth_login_http)
// ---------------------------------------------------------------------------

// authorize GETs /oauth/authorize with browser HTML headers and returns the
// final URL (redirects followed). Raised on Cloudflare challenge (no solver).
func (c *OAuthClient) authorize(ctx context.Context, authorizeURL string) (string, error) {
	headers := map[string]string{
		"Accept":                    "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Referer":                   c.Issuer + "/",
		"Upgrade-Insecure-Requests": "1",
		"User-Agent":                c.UA,
	}
	resp, _, err := c.get(ctx, authorizeURL, headers, true)
	if err != nil {
		return "", err
	}
	if resp.StatusCode == 403 || resp.StatusCode == 503 || resp.StatusCode == 429 {
		return "", fmt.Errorf("Cloudflare 挑战拦截 auth.openai.com (HTTP %d) — 请检查出口 IP / 代理是否被风控", resp.StatusCode)
	}
	final := resp.Request.URL.String()
	c.log("[OAuth] /oauth/authorize -> %d final=%s", resp.StatusCode, trunc(final, 140))
	return final, nil
}

// authorizeContinue POSTs the email to advance the auth state machine.
func (c *OAuthClient) authorizeContinue(ctx context.Context, email, referer string) (*http.Response, []byte, error) {
	headers := oauthJSONHeaders(referer, c)
	if err := c.genRequestSentinel(ctx, "authorize_continue", headers); err != nil {
		return nil, nil, err
	}
	return c.postJSONRememberSession(ctx, c.Issuer+"/api/accounts/authorize/continue", headers, map[string]any{
		"username":    map[string]any{"kind": "email", "value": email},
		"screen_hint": "login_or_signup",
	})
}

// passwordVerify POSTs the account password (sentinel flow password_verify).
func (c *OAuthClient) passwordVerify(ctx context.Context, password, referer string) (*http.Response, []byte, error) {
	headers := oauthJSONHeaders(referer, c)
	if err := c.genRequestSentinel(ctx, "password_verify", headers); err != nil {
		return nil, nil, err
	}
	return c.postJSONRememberSession(ctx, c.Issuer+"/api/accounts/password/verify", headers, map[string]any{"password": password})
}

// mfaIssueChallenge requests a fresh TOTP challenge for the verified password session.
func (c *OAuthClient) mfaIssueChallenge(ctx context.Context, factorID, referer string) (*http.Response, []byte, error) {
	headers := oauthJSONHeaders(referer, c)
	return c.postJSON(ctx, c.Issuer+"/api/accounts/mfa/issue_challenge", headers, map[string]any{
		"type":                  "totp",
		"id":                    factorID,
		"force_fresh_challenge": false,
	}, false)
}

// mfaVerify POSTs a TOTP code to /api/accounts/mfa/verify (sentinel flow password_verify).
func (c *OAuthClient) mfaVerify(ctx context.Context, factorID, code, referer string) (*http.Response, []byte, error) {
	headers := oauthJSONHeaders(referer, c)
	if err := c.genRequestSentinel(ctx, "password_verify", headers); err != nil {
		return nil, nil, err
	}
	return c.postJSONRememberSession(ctx, c.Issuer+"/api/accounts/mfa/verify", headers, map[string]any{
		"type": "totp",
		"id":   factorID,
		"code": code,
	})
}

// passwordlessSendOTP requests a passwordless email OTP for accounts that
// answer the email step with the password page (直接邮箱验证码). Matches the
// codex 注册机 flow: no sentinel token is attached to this endpoint.
func (c *OAuthClient) passwordlessSendOTP(ctx context.Context, referer string) (*http.Response, []byte, error) {
	headers := oauthJSONHeaders(referer, c)
	return c.postJSONRememberSession(ctx, c.Issuer+"/api/accounts/passwordless/send-otp", headers, map[string]any{})
}

// emailOTPValidate POSTs a code to /api/accounts/email-otp/validate (no sentinel).
func (c *OAuthClient) emailOTPValidate(ctx context.Context, code, referer string) (*http.Response, []byte, error) {
	headers := oauthJSONHeaders(referer, c)
	return c.postJSONRememberSession(ctx, c.Issuer+"/api/accounts/email-otp/validate", headers, map[string]any{"code": code})
}

func (c *OAuthClient) postJSONRememberSession(ctx context.Context, rawURL string, headers map[string]string, body any) (*http.Response, []byte, error) {
	resp, raw, err := c.postJSON(ctx, rawURL, headers, body, false)
	if err == nil && resp != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		c.rememberAuthSession(raw)
	}
	return resp, raw, err
}

func (c *OAuthClient) rememberAuthSession(raw []byte) {
	m, ok := parseJSON(raw)
	if !ok {
		return
	}
	session, _ := m["oai-client-auth-session"].(map[string]any)
	if session == nil {
		if data, ok := m["data"].(map[string]any); ok {
			session, _ = data["oai-client-auth-session"].(map[string]any)
		}
	}
	if len(session) == 0 {
		return
	}
	c.authSession = session
	if workspaces, _ := session["workspaces"].([]any); len(workspaces) > 0 {
		c.log("[OAuth] 已缓存 auth session workspaces=%d", len(workspaces))
	}
}

// clientAuthSessionDump refreshes the affinity cookie (codex client_auth_session_dump).
func (c *OAuthClient) clientAuthSessionDump(ctx context.Context, refererPath string) {
	headers := authJSONHeaders(refererPath, c)
	delete(headers, "Content-Type")
	resp, _, err := c.get(ctx, c.Issuer+"/api/accounts/client_auth_session_dump", headers, false)
	if err != nil {
		c.log("[OAuth] client_auth_session_dump 异常（忽略）: %v", err)
		return
	}
	c.log("[OAuth] client_auth_session_dump -> %d", resp.StatusCode)
}

// addPhoneSend tries the 3 candidate add-phone/send endpoints.
func (c *OAuthClient) addPhoneSend(ctx context.Context, phone, referer string) (bool, string, string) {
	sendReferer := referer
	if !strings.HasPrefix(sendReferer, "http") {
		sendReferer = c.Issuer + "/add-phone"
	}
	e164 := toE164Phone(phone)
	if e164 == "" {
		return false, "", "empty_phone_number"
	}
	if !strings.Contains(sendReferer, "add-phone") {
		sendReferer = c.Issuer + "/add-phone"
	}
	headers := authJSONHeaders(sendReferer, c)
	for k, v := range traceHeaders() {
		headers[k] = v
	}
	candidates := []struct {
		path string
		body map[string]any
	}{
		{"/api/accounts/add-phone/send", map[string]any{"phone_number": e164, "channel": "sms"}},
		{"/api/accounts/add-phone/send", map[string]any{"phone_number": e164}},
		{"/api/accounts/phone/send", map[string]any{"phone_number": e164, "channel": "sms"}},
		{"/api/accounts/phone/send", map[string]any{"phone": e164}},
	}
	skipLegacy := false
	lastErr := "phone_send_failed"
	sendData := map[string]any{}
	for _, cand := range candidates {
		if skipLegacy && !strings.Contains(cand.path, "/add-phone/") {
			break
		}
		resp, raw, err := c.postJSON(ctx, c.Issuer+cand.path, headers, cand.body, false)
		if err != nil {
			lastErr = err.Error()
			continue
		}
		if resp.StatusCode == 200 || resp.StatusCode == 201 || resp.StatusCode == 204 {
			if m, ok := parseJSON(raw); ok {
				sendData = m
			}
			c.rememberAuthSession(raw)
			continueURL := stringOrEmpty(sendData, "continue_url")
			c.log("[OAuth] add-phone/send -> %d 已发送 number=%s next=%s", resp.StatusCode, maskPhone(e164), trunc(continueURL, 120))
			return true, continueURL, ""
		}
		lastErr = fmt.Sprintf("%d: %s", resp.StatusCode, brief(raw))
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && strings.Contains(cand.path, "/add-phone/") {
			skipLegacy = true
		}
	}
	c.log("[OAuth] add-phone/send 失败 number=%s: %s", maskPhone(e164), lastErr)
	return false, "", lastErr
}

// phoneOTPValidate tries the 5 candidate phone-otp endpoints.
func (c *OAuthClient) phoneOTPValidate(ctx context.Context, code, phone, referer string) (bool, string, string) {
	if referer == "" || (!strings.Contains(referer, "phone-verification") && !strings.Contains(referer, "phone-otp")) {
		referer = c.Issuer + "/phone-verification"
	}
	headers := authJSONHeaders(referer, c)
	for k, v := range traceHeaders() {
		headers[k] = v
	}
	if err := c.genRequestSentinel(ctx, "verify_phone_otp", headers); err != nil {
		c.log("[OAuth] phone-otp/validate sentinel 生成失败，继续尝试: %v", err)
	}
	e164 := toE164Phone(phone)
	candidates := []struct {
		path string
		body map[string]any
	}{
		{"/api/accounts/phone-otp/validate", map[string]any{"code": code}},
		{"/api/accounts/phone-otp/validate", map[string]any{"phone_number": e164, "code": code}},
		{"/api/accounts/phone/verify", map[string]any{"code": code}},
		{"/api/accounts/phone/verify", map[string]any{"phone_number": e164, "code": code}},
		{"/api/accounts/add-phone/verify", map[string]any{"code": code}},
	}
	lastErr := "phone_verify_failed"
	for _, cand := range candidates {
		resp, raw, err := c.postJSON(ctx, c.Issuer+cand.path, headers, cand.body, false)
		if err != nil {
			lastErr = err.Error()
			continue
		}
		if resp.StatusCode != 200 {
			lastErr = fmt.Sprintf("%d: %s", resp.StatusCode, brief(raw))
			continue
		}
		data := map[string]any{}
		if m, ok := parseJSON(raw); ok {
			data = m
		}
		c.rememberAuthSession(raw)
		c.log("[OAuth] phone-otp/validate -> %d", resp.StatusCode)
		return true, stringOrEmpty(data, "continue_url"), ""
	}
	c.log("[OAuth] phone-otp/validate 失败: %s", lastErr)
	return false, "", lastErr
}

// openAuthPage GETs an auth.openai.com HTML page so cookies/session match the
// browser navigation after add-phone/send (continue_url → /phone-verification).
func (c *OAuthClient) openAuthPage(ctx context.Context, pageURL, referer string) {
	if pageURL == "" {
		return
	}
	if strings.HasPrefix(pageURL, "/") {
		pageURL = c.Issuer + pageURL
	}
	if referer == "" {
		referer = c.Issuer + "/add-phone"
	} else if strings.HasPrefix(referer, "/") {
		referer = c.Issuer + referer
	}
	headers := map[string]string{
		"Accept":                    "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Referer":                   referer,
		"Upgrade-Insecure-Requests": "1",
		"User-Agent":                c.UA,
	}
	resp, _, err := c.get(ctx, pageURL, headers, true)
	if err != nil {
		c.log("[OAuth] 打开页面失败 %s: %v", trunc(pageURL, 120), err)
		return
	}
	c.log("[OAuth] GET %s -> %d", trunc(pageURL, 120), resp.StatusCode)
}

// decodeOAuthSessionCookie mirrors codex _decode_oauth_session_cookie.
func (c *OAuthClient) decodeOAuthSessionCookie() (map[string]any, bool) {
	if c == nil || c.jar == nil {
		return nil, false
	}
	hosts := []string{"auth.openai.com", ".auth.openai.com", "openai.com", ".openai.com"}
	for _, host := range hosts {
		u := &url.URL{Scheme: "https", Host: host}
		for _, cookie := range c.jar.Cookies(u) {
			if !strings.Contains(cookie.Name, "oai-client-auth-session") {
				continue
			}
			if m, ok := decodeSessionCookieValue(cookie.Value); ok {
				return m, true
			}
		}
	}
	return nil, false
}

func decodeSessionCookieValue(raw string) (map[string]any, bool) {
	rawVal := strings.TrimSpace(raw)
	if rawVal == "" {
		return nil, false
	}
	candidates := []string{rawVal}
	if decoded, err := url.QueryUnescape(rawVal); err == nil && decoded != rawVal {
		candidates = append(candidates, decoded)
	}
	for _, val := range candidates {
		if (strings.HasPrefix(val, "\"") && strings.HasSuffix(val, "\"")) ||
			(strings.HasPrefix(val, "'") && strings.HasSuffix(val, "'")) {
			val = val[1 : len(val)-1]
		}
		// Cookie is "<base64url-json>.<sig>". The JSON itself may contain dots,
		// so try the prefix first, then the whole value.
		parts := []string{val}
		if idx := strings.Index(val, "."); idx > 0 {
			parts = append([]string{val[:idx]}, parts...)
		}
		for _, part := range parts {
			decodedBytes := decodeBase64Flexible(part)
			if len(decodedBytes) == 0 {
				continue
			}
			var m map[string]any
			if err := json.Unmarshal(decodedBytes, &m); err == nil && len(m) > 0 {
				return m, true
			}
		}
	}
	return nil, false
}

func decodeBase64Flexible(part string) []byte {
	part = strings.TrimSpace(part)
	if part == "" {
		return nil
	}
	raw := strings.TrimRight(part, "=")
	if decoded, err := base64.RawURLEncoding.DecodeString(raw); err == nil {
		return decoded
	}
	if decoded, err := base64.RawStdEncoding.DecodeString(raw); err == nil {
		return decoded
	}
	padded := raw
	if pad := len(padded) % 4; pad != 0 {
		padded += strings.Repeat("=", 4-pad)
	}
	if decoded, err := base64.URLEncoding.DecodeString(padded); err == nil {
		return decoded
	}
	if decoded, err := base64.StdEncoding.DecodeString(padded); err == nil {
		return decoded
	}
	return nil
}

// followForCode walks redirects (max 16 hops) looking for an authorization code.
func (c *OAuthClient) followForCode(ctx context.Context, startURL, referer string) (string, string) {
	headers := map[string]string{
		"Accept":                    "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Upgrade-Insecure-Requests": "1",
		"User-Agent":                c.UA,
	}
	if referer != "" {
		headers["Referer"] = referer
	}
	current := startURL
	last := startURL
	for hop := 0; hop < 16; hop++ {
		resp, raw, err := c.get(ctx, current, headers, false)
		if err != nil {
			c.log("[OAuth] follow[%d] 请求异常: %v", hop+1, err)
			return "", last
		}
		last = resp.Request.URL.String()
		c.log("[OAuth] follow[%d] %d %s", hop+1, resp.StatusCode, trunc(last, 140))
		if code := extractCodeFromURL(last); code != "" {
			return code, last
		}
		if resp.StatusCode == 301 || resp.StatusCode == 302 || resp.StatusCode == 303 ||
			resp.StatusCode == 307 || resp.StatusCode == 308 {
			loc := resp.Header.Get("Location")
			if loc == "" {
				loc = locationFromHTML(raw)
			}
			if loc == "" {
				return "", last
			}
			loc = c.resolveIssuerURL(loc)
			if code := extractCodeFromURL(loc); code != "" {
				return code, loc
			}
			current = loc
			headers["Referer"] = last
			continue
		}
		if loc := locationFromHTML(raw); loc != "" {
			loc = c.resolveIssuerURL(loc)
			if code := extractCodeFromURL(loc); code != "" {
				return code, loc
			}
			current = loc
			headers["Referer"] = last
			continue
		}
		return "", last
	}
	return "", last
}

func (c *OAuthClient) resolveIssuerURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		return raw
	}
	if strings.HasPrefix(raw, "/") {
		return c.Issuer + raw
	}
	return c.Issuer + "/" + strings.TrimLeft(raw, "/")
}

func locationFromHTML(raw []byte) string {
	text := string(raw)
	for _, marker := range []string{`href="`, `href='`} {
		idx := strings.Index(text, marker)
		if idx < 0 {
			continue
		}
		rest := text[idx+len(marker):]
		end := strings.IndexAny(rest, `"'`)
		if end <= 0 {
			continue
		}
		href := strings.TrimSpace(rest[:end])
		if strings.Contains(href, "code=") || strings.Contains(href, "/api/accounts/consent") || strings.Contains(href, "/auth/callback") {
			return href
		}
	}
	return ""
}

// allowRedirectExtractCode follows redirects (fully) and hunts for the code.
func (c *OAuthClient) allowRedirectExtractCode(ctx context.Context, rawURL, referer string) string {
	headers := map[string]string{
		"Accept":                    "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Upgrade-Insecure-Requests": "1",
		"User-Agent":                c.UA,
	}
	if referer != "" {
		headers["Referer"] = referer
	}
	resp, _, err := c.get(ctx, rawURL, headers, true)
	if err != nil {
		c.log("[OAuth] allow_redirect 异常: %v", err)
		return ""
	}
	final := resp.Request.URL.String()
	if code := extractCodeFromURL(final); code != "" {
		return code
	}
	return ""
}

// workspaceSelect POSTs the chosen workspace id.
func (c *OAuthClient) workspaceSelect(ctx context.Context, workspaceID, referer string) (*http.Response, []byte, error) {
	if workspaceID == "" {
		return nil, nil, fmt.Errorf("workspace_id 为空")
	}
	headers := oauthJSONHeaders(referer, c)
	return c.postJSONRememberSession(ctx, c.Issuer+"/api/accounts/workspace/select", headers, map[string]any{"workspace_id": workspaceID})
}

// organizationSelect POSTs org/project selection.
func (c *OAuthClient) organizationSelect(ctx context.Context, orgID, projectID, referer string) (*http.Response, []byte, error) {
	body := map[string]any{"org_id": orgID}
	if projectID != "" {
		body["project_id"] = projectID
	}
	headers := oauthJSONHeaders(referer, c)
	return c.postJSONRememberSession(ctx, c.Issuer+"/api/accounts/organization/select", headers, body)
}

// directConsent follows the live consent document. POST /api/accounts/consent
// is not a valid method (405); the code comes from GET continue_url after
// workspace/select, or GET /api/accounts/consent?consent_challenge=...
func (c *OAuthClient) directConsent(ctx context.Context, consentURL string) string {
	if code := c.consentFromPage(ctx, consentURL); code != "" {
		return code
	}
	c.log("[OAuth] consent 页没有 consent_challenge，不能空 POST /api/accounts/consent")
	return ""
}

// consentFromPage reads the consent document and follows the GET consent URL
// embedded by the login-web page (consent_challenge query).
func (c *OAuthClient) consentFromPage(ctx context.Context, consentURL string) string {
	headers := map[string]string{
		"Accept":                    "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8",
		"Upgrade-Insecure-Requests": "1",
		"User-Agent":                c.UA,
		"Referer":                   consentURL,
	}
	resp, raw, err := c.get(ctx, consentURL, headers, false)
	if err != nil {
		c.log("[OAuth] consent 页面读取失败: %v", err)
		return ""
	}
	final := resp.Request.URL.String()
	if code := extractCodeFromURL(final); code != "" {
		return code
	}
	if loc := resp.Header.Get("Location"); loc != "" {
		loc = c.resolveIssuerURL(loc)
		if code := extractCodeFromURL(loc); code != "" {
			return code
		}
		if code, _ := c.followForCode(ctx, loc, consentURL); code != "" {
			return code
		}
	}
	if href := consentChallengeHref(raw); href != "" {
		href = c.resolveIssuerURL(href)
		c.log("[OAuth] consent 页面含 consent_challenge，改为 GET")
		if code := extractCodeFromURL(href); code != "" {
			return code
		}
		if code, _ := c.followForCode(ctx, href, consentURL); code != "" {
			return code
		}
	}
	return ""
}

func consentChallengeHref(raw []byte) string {
	text := string(raw)
	idx := strings.Index(text, "/api/accounts/consent?consent_challenge=")
	if idx < 0 {
		idx = strings.Index(text, "consent_challenge=")
		if idx < 0 {
			return ""
		}
	}
	start := idx
	if start > 0 && text[start-1] == '"' || (start > 0 && text[start-1] == '\'') {
		// keep start at path
	}
	end := start
	for end < len(text) && text[end] != '"' && text[end] != '\'' && text[end] != ' ' && text[end] != '<' && text[end] != '\\' && text[end] != '\n' && text[end] != '\r' {
		end++
	}
	href := strings.ReplaceAll(text[start:end], `\u0026`, "&")
	href = strings.ReplaceAll(href, `&amp;`, "&")
	if !strings.Contains(href, "consent_challenge=") {
		return ""
	}
	if strings.HasPrefix(href, "consent_challenge=") {
		return "/api/accounts/consent?" + href
	}
	return href
}

func (c *OAuthClient) codeFromAuthStep(ctx context.Context, status int, location string, raw []byte, referer string) string {
	if status == 301 || status == 302 || status == 303 || status == 307 || status == 308 {
		loc := c.resolveIssuerURL(location)
		if loc == "" {
			loc = c.resolveIssuerURL(locationFromHTML(raw))
		}
		if loc == "" {
			return ""
		}
		if code := extractCodeFromURL(loc); code != "" {
			return code
		}
		if code, _ := c.followForCode(ctx, loc, referer); code != "" {
			return code
		}
		return c.allowRedirectExtractCode(ctx, loc, referer)
	}
	if status == 200 {
		if m, ok := parseJSON(raw); ok {
			cont := stringOrEmpty(m, "continue_url")
			if cont == "" {
				if page, ok := m["page"].(map[string]any); ok {
					if payload, ok := page["payload"].(map[string]any); ok {
						cont = stringOrEmpty(payload, "url")
					}
				}
			}
			if cont != "" {
				cont = c.resolveIssuerURL(cont)
				c.log("[OAuth] continue_url=%s", trunc(cont, 160))
				if code := extractCodeFromURL(cont); code != "" {
					return code
				}
				if code, _ := c.followForCode(ctx, cont, referer); code != "" {
					return code
				}
				return c.allowRedirectExtractCode(ctx, cont, referer)
			}
		}
		if href := consentChallengeHref(raw); href != "" {
			href = c.resolveIssuerURL(href)
			if code, _ := c.followForCode(ctx, href, referer); code != "" {
				return code
			}
		}
	}
	return ""
}

// submitWorkspaceAndOrg mirrors the live Codex consent flow:
// session.workspaces[0] -> POST /api/accounts/workspace/select -> GET continue_url
// (which 302s to GET /api/accounts/consent?consent_challenge=... -> callback?code=).
func (c *OAuthClient) submitWorkspaceAndOrg(ctx context.Context, consentURL string) string {
	sessionData, ok := c.decodeOAuthSessionCookie()
	if !ok && len(c.authSession) > 0 {
		c.log("[OAuth] cookie 无法解码，使用 OTP 响应里的 auth session")
		sessionData, ok = c.authSession, true
	}
	if !ok {
		c.log("[OAuth] 无法解码 oai-client-auth-session, 尝试从 consent 页提取 GET consent")
		return c.directConsent(ctx, consentURL)
	}
	workspaces, _ := sessionData["workspaces"].([]any)
	if len(workspaces) == 0 {
		c.log("[OAuth] session 中没有 workspace 信息，直接走 consent 页")
		return c.directConsent(ctx, consentURL)
	}
	ws0, _ := workspaces[0].(map[string]any)
	workspaceID, _ := ws0["id"].(string)
	if workspaceID == "" {
		c.log("[OAuth] workspace_id 为空")
		return c.directConsent(ctx, consentURL)
	}
	c.log("[OAuth] workspace/select id=%s", workspaceID)

	resp, raw, err := c.workspaceSelect(ctx, workspaceID, consentURL)
	if err != nil {
		c.log("[OAuth] workspace/select 异常: %v", err)
		return c.directConsent(ctx, consentURL)
	}
	status := resp.StatusCode
	c.log("[OAuth] workspace/select -> %d", status)
	if code := c.codeFromAuthStep(ctx, status, resp.Header.Get("Location"), raw, consentURL); code != "" {
		return code
	}
	if status != 200 {
		c.log("[OAuth] workspace/select 失败: %d body=%s", status, brief(raw))
		return c.directConsent(ctx, consentURL)
	}
	wsData, ok := parseJSON(raw)
	if !ok {
		c.log("[OAuth] workspace/select 响应不是 JSON, 回退 consent 页")
		return c.directConsent(ctx, consentURL)
	}
	wsNext, _ := wsData["continue_url"].(string)
	dataMap, _ := wsData["data"].(map[string]any)
	orgs, _ := dataMap["orgs"].([]any)

	orgID := ""
	projectID := ""
	if len(orgs) > 0 {
		if org0, ok := orgs[0].(map[string]any); ok {
			orgID, _ = org0["id"].(string)
			if projects, ok := org0["projects"].([]any); ok && len(projects) > 0 {
				if p0, ok := projects[0].(map[string]any); ok {
					projectID, _ = p0["id"].(string)
				}
			}
		}
	}

	if orgID != "" {
		orgReferer := consentURL
		if wsNext != "" {
			orgReferer = wsNext
			if !strings.HasPrefix(orgReferer, "http") {
				orgReferer = c.Issuer + orgReferer
			}
		}
		respOrg, rawOrg, err := c.organizationSelect(ctx, orgID, projectID, orgReferer)
		if err == nil {
			orgStatus := respOrg.StatusCode
			c.log("[OAuth] organization/select -> %d", orgStatus)
			if code := c.codeFromAuthStep(ctx, orgStatus, respOrg.Header.Get("Location"), rawOrg, orgReferer); code != "" {
				return code
			}
		}
	}

	if wsNext != "" {
		wsNext = c.resolveIssuerURL(wsNext)
		if code, _ := c.followForCode(ctx, wsNext, consentURL); code != "" {
			return code
		}
		return c.allowRedirectExtractCode(ctx, wsNext, consentURL)
	}
	return c.directConsent(ctx, consentURL)
}

// tokenExchange POSTs the authorization code at /oauth/token (form-encoded).
func (c *OAuthClient) tokenExchange(ctx context.Context, code, codeVerifier string) (map[string]any, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", c.RedirectURI)
	form.Set("client_id", c.ClientID)
	form.Set("code_verifier", codeVerifier)
	headers := map[string]string{"User-Agent": c.UA}
	resp, raw, err := c.postForm(ctx, c.Issuer+"/oauth/token", headers, form, false)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("token 交换失败: %d %s", resp.StatusCode, brief(raw))
	}
	m, ok := parseJSON(raw)
	if !ok {
		return nil, fmt.Errorf("token 响应解析失败")
	}
	if _, ok := m["access_token"].(string); !ok || m["access_token"] == "" {
		return nil, fmt.Errorf("token 响应缺少 access_token")
	}
	return m, nil
}

func stringOrEmpty(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func trunc(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

func jsonDump(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}
