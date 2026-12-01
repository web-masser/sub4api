package reauthorize

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// Pickup method registry (取件方式)
// ---------------------------------------------------------------------------

// PickupMethod describes one available 取件方式. Group is "microsoft" (微软账号)
// or "icloud" (iCloud账号). Requires lists the PickupInfo fields needed.
type PickupMethod struct {
	ID       string   `json:"id"`
	Group    string   `json:"group"`
	Name     string   `json:"name"`
	Requires []string `json:"requires"`
	Desc     string   `json:"desc"`
}

var pickupMethods = []PickupMethod{
	{
		ID: "microsoft_nerver", Group: "microsoft",
		Name:     "Nerver 取件",
		Requires: []string{"email", "password", "client_id", "token"},
		Desc:     "用完整取件串（email----password----clientid----token）调用 cha.nerver.cc 接口拉取 INBOX 邮件并提取验证码",
	},
	{
		ID: "microsoft_xunyou", Group: "microsoft",
		Name:     "寻游取件",
		Requires: []string{"email", "client_id", "token"},
		Desc:     "调用 xunmail.cn graph/mail-all 接口（email + client_id + refresh_token）拉取 INBOX 邮件并提取验证码",
	},
	{
		ID: "microsoft_graph", Group: "microsoft",
		Name:     "Microsoft Graph API 取件",
		Requires: []string{"email", "client_id", "token"},
		Desc:     "用账号自带的 refresh_token 换 Graph access_token，拉 INBOX+Junk 邮件提取验证码",
	},
	{
		ID: "microsoft_520", Group: "microsoft",
		Name:     "520mail 取件",
		Requires: []string{"email", "client_id", "token", "password"},
		Desc:     "调用 http://520mail.top/api/mail-all 接口取件（refresh_token + client_id + email + mailbox=INBOX + response_type=json）",
	},
	{
		ID: "microsoft_imap", Group: "microsoft",
		Name:     "IMAP 取件",
		Requires: []string{"email", "password"},
		Desc:     "直连 outlook.office365.com:993，用邮箱+应用专用密码搜索 OpenAI 邮件并提取验证码（不支持代理）",
	},
	{
		ID: "microsoft_outlook_web", Group: "microsoft",
		Name:     "Outlook Web 会话取件",
		Requires: []string{"email", "token"},
		Desc:     "用 Outlook 的 M.C 会话 Token 访问 substrate.office.com 搜索接口搜索 OpenAI 邮件并提取验证码",
	},
	{
		ID: "icloud_show", Group: "icloud",
		Name:     "iCloud 取件（show 链接）",
		Requires: []string{"email", "show_url"},
		Desc:     "账号自带取件链接 http://icloudapi.xyz/show/<encoded>/<email>，直接 GET 该链接拿收件箱内容并提取验证码",
	},
	{
		ID: "ac_latest", Group: "ac",
		Name:     "AC 授权码取件",
		Requires: []string{"result_token"},
		Desc:     "用 AC 兑换令牌（resultToken）GET ac.getmodel.net /api/redeem/<token>/mail/latest 拿最新邮件与验证码",
	},
	{
		ID: "yydsmail", Group: "temp",
		Name:     "YYDS 临时邮箱取件",
		Requires: []string{"token"},
		Desc:     "通过 YYDS Mail API 用 mail_token 拉取临时邮箱邮件（适合无密码登录路径）",
	},
}

// PickupMethods returns the full list of available 取件方式.
func PickupMethods() []PickupMethod {
	out := make([]PickupMethod, len(pickupMethods))
	copy(out, pickupMethods)
	return out
}

// PickupMethodByID returns the method descriptor or nil.
func PickupMethodByID(id string) *PickupMethod {
	for i := range pickupMethods {
		if pickupMethods[i].ID == id {
			return &pickupMethods[i]
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Pickup provider interface
// ---------------------------------------------------------------------------

// Mail is one fetched message.
type Mail struct {
	ID         string `json:"id"`
	From       string `json:"from"`
	Subject    string `json:"subject"`
	Body       string `json:"body"`
	ReceivedAt time.Time
}

// PickupProvider fetches mails for an account's mailbox.
type PickupProvider interface {
	// FetchMails returns messages received at/after since (newest first).
	FetchMails(ctx context.Context, since time.Time) ([]Mail, error)
}

// NewPickupProvider builds the provider selected by methodID.
func NewPickupProvider(methodID string, info PickupInfo, proxy string) (PickupProvider, error) {
	return NewPickupProviderWithClient(methodID, info, proxy, nil)
}

// NewPickupProviderWithClient is NewPickupProvider with an optional shared
// http.Client (nil uses a default 20s-timeout client).
func NewPickupProviderWithClient(methodID string, info PickupInfo, proxy string, client *http.Client) (PickupProvider, error) {
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	switch methodID {
	case "microsoft_nerver":
		return &NerverPickup{Email: info.Email, Password: info.Password, ClientID: info.ClientID, Token: info.Token, Client: client}, nil
	case "microsoft_xunyou":
		return &XunyouPickup{Email: info.Email, ClientID: info.ClientID, Token: info.Token, Client: client}, nil
	case "microsoft_graph":
		return &GraphPickup{Email: info.Email, ClientID: info.ClientID, Token: info.Token, Proxy: proxy}, nil
	case "microsoft_520":
		return &Mail520Pickup{Email: info.Email, ClientID: info.ClientID, Token: info.Token, Password: info.Password, Proxy: proxy}, nil
	case "microsoft_imap":
		return &IMAPPickup{Email: info.Email, Password: info.Password}, nil
	case "microsoft_outlook_web":
		return &OutlookWebPickup{Email: info.Email, Token: info.Token, Proxy: proxy}, nil
	case "icloud_show":
		return &ICloudShowPickup{Email: info.Email, ShowURL: info.ShowURL, Proxy: proxy}, nil
	case "ac_latest":
		return &ACLatestPickup{ResultToken: info.Token, Cookie: info.ACCookie, Authorization: info.ACAuthorization, Client: client}, nil
	case "yydsmail":
		return &YYDSMailPickup{Token: info.Token, Proxy: proxy}, nil
	}
	return nil, fmt.Errorf("未知取件方式: %s", methodID)
}

// ---------------------------------------------------------------------------
// Verification code extraction (ported from codex email/temp_email.go)
// ---------------------------------------------------------------------------

var (
	mailCodeRe  = regexp.MustCompile(`(?i)(?:verification\s*code|code|验证代码|验证码)[：:\s]+(\d{6})`)
	mailCodeRe2 = regexp.MustCompile(`(\d{6})\s*(?:is your|为您的)`)
	htmlBlockRe = regexp.MustCompile(`(?i)<(br|p|div|tr|li|h[1-6])[^>]*>`)
	htmlTagRe   = regexp.MustCompile(`<[^>]+>`)
	spaceRe     = regexp.MustCompile(`[ \t]+`)
	newlineRe   = regexp.MustCompile(`\n{3,}`)
)

func isBlacklistedCode(code string) bool {
	return code == "000000" || code == "111111" || code == "123456" || code == "177010"
}

// StripHTMLTags converts an HTML mail body to plain text (graph_email.go port).
func StripHTMLTags(html string) string {
	text := htmlBlockRe.ReplaceAllString(html, "\n")
	text = htmlTagRe.ReplaceAllString(text, " ")
	text = spaceRe.ReplaceAllString(text, " ")
	text = newlineRe.ReplaceAllString(text, "\n\n")
	return strings.TrimSpace(text)
}

// ExtractVerificationCode extracts a 6-digit verification code from a mail body.
func ExtractVerificationCode(text string) string {
	text = StripHTMLTags(text)
	for _, re := range []*regexp.Regexp{mailCodeRe, mailCodeRe2} {
		m := re.FindStringSubmatch(text)
		if len(m) == 2 && !isBlacklistedCode(m[1]) {
			return m[1]
		}
	}
	if code := pick6(text); code != "" && !isBlacklistedCode(code) {
		return code
	}
	return ""
}

// isOpenAIMail reports whether a mail is plausibly from OpenAI.
func isOpenAIMail(m Mail) bool {
	from := strings.ToLower(m.From)
	subject := strings.ToLower(m.Subject)
	if strings.Contains(from, "openai.com") || strings.Contains(from, "tm.openai.com") {
		return true
	}
	return strings.Contains(subject, "openai") || strings.Contains(subject, "code") ||
		strings.Contains(subject, "verification") || strings.Contains(subject, "验证码")
}

// WaitForOTP polls a pickup provider until a verification code appears in a mail
// received at/after since, or the timeout elapses (codex WaitForOTP port).
func WaitForOTP(ctx context.Context, p PickupProvider, since time.Time, timeout time.Duration, logf func(string, ...any)) (string, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	start := time.Now()
	deadline := start.Add(timeout)
	processed := map[string]bool{}
	attempt := 0
	for time.Now().Before(deadline) {
		attempt++
		if err := ctx.Err(); err != nil {
			return "", err
		}
		mails, err := p.FetchMails(ctx, since)
		if err != nil {
			if attempt%5 == 0 {
				logf("[取件] 拉取邮件失败: %v", err)
			}
		} else {
			for _, m := range mails {
				if m.ID != "" {
					if processed[m.ID] {
						continue
					}
					processed[m.ID] = true
				}
				if !since.IsZero() && !m.ReceivedAt.IsZero() && m.ReceivedAt.Before(since) {
					continue
				}
				if !isOpenAIMail(m) {
					continue
				}
				body := m.Subject + "\n" + m.Body
				if code := ExtractVerificationCode(body); code != "" {
					logf("[取件] 从邮件 (%s) 提取到验证码 %s", m.Subject, code)
					return code, nil
				}
			}
		}
		if attempt%3 == 0 {
			logf("[取件] 暂未收到验证码，继续等待 (%ds/%ds)", int(time.Since(start).Seconds()), int(timeout.Seconds()))
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return "", fmt.Errorf("等待邮件验证码超时 (%ds)", int(timeout.Seconds()))
}

// ---------------------------------------------------------------------------
// HTTP helper used by the HTTP-based providers
// ---------------------------------------------------------------------------

func httpGetWithProxy(ctx context.Context, rawURL, proxy string, timeout time.Duration, headers map[string]string) (*http.Response, []byte, error) {
	resp, raw, err := doHTTPGetWithProxy(ctx, rawURL, proxy, timeout, headers)
	if err != nil && strings.Contains(err.Error(), "unexpected protocol version") && strings.HasPrefix(proxy, "socks5://") {
		// SOCKS5→HTTP fallback: the proxy doesn't speak SOCKS5
		fallback := strings.Replace(proxy, "socks5://", "http://", 1)
		resp, raw, err = doHTTPGetWithProxy(ctx, rawURL, fallback, timeout, headers)
	}
	return resp, raw, err
}

func doHTTPGetWithProxy(ctx context.Context, rawURL, proxy string, timeout time.Duration, headers map[string]string) (*http.Response, []byte, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if proxy != "" {
		if pu, err := normalizeProxyURL(proxy); err == nil {
			transport.Proxy = http.ProxyURL(pu)
		}
	}
	client := &http.Client{Transport: transport, Timeout: timeout}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	resp.Body.Close()
	return resp, raw, nil
}

// normalizeProxyURL converts "host:port[:user:pass]"-style strings to *url.URL.
func normalizeProxyURL(proxy string) (*url.URL, error) {
	proxy = strings.TrimSpace(proxy)
	if proxy == "" {
		return nil, fmt.Errorf("empty proxy")
	}
	if strings.HasPrefix(proxy, "http://") || strings.HasPrefix(proxy, "https://") || strings.HasPrefix(proxy, "socks5://") {
		return url.Parse(proxy)
	}
	parts := strings.Split(proxy, ":")
	switch len(parts) {
	case 2:
		return &url.URL{Scheme: "http", Host: net.JoinHostPort(parts[0], parts[1])}, nil
	case 4:
		return &url.URL{Scheme: "http", Host: net.JoinHostPort(parts[0], parts[1]), User: url.UserPassword(parts[2], parts[3])}, nil
	default:
		return nil, fmt.Errorf("invalid proxy format: %s", proxy)
	}
}

// ---------------------------------------------------------------------------
// Microsoft Graph 取件
// ---------------------------------------------------------------------------

// GraphPickup uses the account's refresh_token to obtain a Graph access token
// then polls INBOX + Junk for the OpenAI verification mail.
type GraphPickup struct {
	Email    string
	ClientID string
	Token    string
	Proxy    string
}

const graphLoginBase = "https://login.microsoftonline.com"
const graphAPI = "https://graph.microsoft.com/v1.0"

func (g *GraphPickup) refreshAccessToken(ctx context.Context, tenant string) (string, error) {
	form := url.Values{}
	form.Set("client_id", g.ClientID)
	form.Set("refresh_token", g.Token)
	form.Set("grant_type", "refresh_token")
	form.Set("scope", "https://graph.microsoft.com/.default")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, graphLoginBase+"/"+tenant+"/oauth2/v2.0/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("刷新 Graph token 失败 %d (%s) tenant=%s", resp.StatusCode, brief(raw), tenant)
	}
	var data struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(raw, &data); err != nil || data.AccessToken == "" {
		return "", fmt.Errorf("Graph token 响应无 access_token")
	}
	return data.AccessToken, nil
}

// FetchMails implements PickupProvider.
func (g *GraphPickup) FetchMails(ctx context.Context, since time.Time) ([]Mail, error) {
	var accessToken string
	var lastErr error
	tenants := []string{"consumers", "organizations", "common"}
	for _, tenant := range tenants {
		tok, err := g.refreshAccessToken(ctx, tenant)
		if err == nil {
			accessToken = tok
			break
		}
		lastErr = err
	}
	if accessToken == "" {
		return nil, lastErr
	}
	var out []Mail
	for _, folder := range []string{"inbox", "junkemail"} {
		folderURL := graphAPI + "/me/messages"
		if folder == "junkemail" {
			folderURL = graphAPI + "/me/mailFolders/junkemail/messages"
		}
		u, _ := url.Parse(folderURL)
		q := u.Query()
		q.Set("$top", "10")
		q.Set("$select", "id,subject,from,receivedDateTime,body,bodyPreview")
		q.Set("$orderby", "receivedDateTime desc")
		u.RawQuery = q.Encode()
		resp, raw, err := httpGetWithProxy(ctx, u.String(), g.Proxy, 15*time.Second, map[string]string{
			"Authorization": "Bearer " + accessToken,
			"Content-Type":  "application/json",
			"Prefer":        `outlook.body-content-type="text"`,
		})
		if err != nil {
			continue
		}
		if resp.StatusCode != 200 {
			continue
		}
		var data struct {
			Value []struct {
				ID               string `json:"id"`
				Subject          string `json:"subject"`
				BodyPreview      string `json:"bodyPreview"`
				ReceivedDateTime string `json:"receivedDateTime"`
				From             struct {
					EmailAddress struct {
						Address string `json:"address"`
					} `json:"emailAddress"`
				} `json:"from"`
				Body struct {
					ContentType string `json:"contentType"`
					Content     string `json:"content"`
				} `json:"body"`
			} `json:"value"`
		}
		if err := json.Unmarshal(raw, &data); err != nil {
			continue
		}
		for _, v := range data.Value {
			bodyText := v.Body.Content
			if strings.EqualFold(v.Body.ContentType, "html") || strings.Contains(strings.ToLower(bodyText), "<html") || strings.Contains(bodyText, "<div") {
				bodyText = StripHTMLTags(bodyText)
			}
			received, _ := time.Parse(time.RFC3339, v.ReceivedDateTime)
			out = append(out, Mail{
				ID:         v.ID,
				From:       v.From.EmailAddress.Address,
				Subject:    v.Subject,
				Body:       bodyText + "\n" + v.BodyPreview,
				ReceivedAt: received,
			})
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// 520mail 取件
// ---------------------------------------------------------------------------

// Mail520Pickup polls http://520mail.top/api/mail-all.
type Mail520Pickup struct {
	Email    string
	ClientID string
	Token    string
	Password string
	Proxy    string
}

type mail520Item struct {
	ID         string `json:"id"`
	From       string `json:"from"`
	Sender     string `json:"sender"`
	Subject    string `json:"subject"`
	Content    string `json:"content"`
	Text       string `json:"text"`
	ReceivedAt string `json:"received_at"`
	Time       string `json:"time"`
}

const mail520Base = "http://520mail.top/api/mail-all"

func (m *Mail520Pickup) FetchMails(ctx context.Context, since time.Time) ([]Mail, error) {
	var out []Mail
	for _, mailbox := range []string{"INBOX", "Junk"} {
		u, _ := url.Parse(mail520Base)
		q := u.Query()
		q.Set("refresh_token", m.Token)
		q.Set("client_id", m.ClientID)
		q.Set("email", m.Email)
		q.Set("mailbox", mailbox)
		q.Set("response_type", "json")
		q.Set("password", m.Password)
		u.RawQuery = q.Encode()
		resp, raw, err := httpGetWithProxy(ctx, u.String(), m.Proxy, 15*time.Second, map[string]string{
			"Referer": "http://520mail.top/",
			"Accept":  "application/json, text/plain, */*",
		})
		if err != nil || resp.StatusCode != 200 {
			continue
		}
		var list []mail520Item
		var wrapper struct {
			Code    int           `json:"code"`
			Success bool          `json:"success"`
			Data    []mail520Item `json:"data"`
		}
		if err := json.Unmarshal(raw, &wrapper); err == nil && wrapper.Data != nil {
			list = wrapper.Data
		} else if len(wrapper.Data) == 0 {
			var arr []map[string]any
			if err := json.Unmarshal(raw, &arr); err == nil {
				for _, item := range arr {
					list = append(list, mail520Item{
						ID:         str(item, "id"),
						From:       str(item, "from"),
						Sender:     str(item, "sender"),
						Subject:    str(item, "subject"),
						Content:    str(item, "content"),
						Text:       str(item, "text"),
						ReceivedAt: firstNonEmpty(str(item, "received_at"), str(item, "time")),
						Time:       str(item, "time"),
					})
				}
			}
		}
		for _, rawItem := range list {
			body := rawItem.Content
			if body == "" {
				body = rawItem.Text
			}
			from := rawItem.From
			if from == "" {
				from = rawItem.Sender
			}
			out = append(out, Mail{
				ID:         rawItem.ID,
				From:       from,
				Subject:    rawItem.Subject,
				Body:       body,
				ReceivedAt: parseFlexOrZero(rawItem.ReceivedAt),
			})
		}
	}
	return out, nil
}

func str(m map[string]any, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
		return fmt.Sprint(v)
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func parseFlexOrZero(v string) time.Time {
	t, _ := parseFlexibleTime(v)
	return t
}

func parseFlexibleTime(v string) (time.Time, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t, true
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006/01/02 15:04:05", "2006-01-02 15:04", "2006-01-02"} {
		if t, err := time.ParseInLocation(layout, v, time.Local); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// ---------------------------------------------------------------------------
// IMAP 取件（outlook.office365.com:993）
// ---------------------------------------------------------------------------

// IMAPPickup reads the mailbox over IMAP directly (no proxy support).
type IMAPPickup struct {
	Email    string
	Password string
}

const outlookIMAPAddr = "outlook.office365.com:993"

type imapConn struct {
	cn  net.Conn
	r   *bufio.Reader
	tag int
}

func imapDial() (*imapConn, error) {
	cn, err := tls.Dial("tcp", outlookIMAPAddr, &tls.Config{ServerName: "outlook.office365.com"})
	if err != nil {
		return nil, err
	}
	return &imapConn{cn: cn, r: bufio.NewReader(cn), tag: 0}, nil
}

func (c *imapConn) nextTag() string {
	c.tag++
	return fmt.Sprintf("A%03d", c.tag)
}

func (c *imapConn) command(line string) ([]string, error) {
	tag := c.nextTag()
	if _, err := fmt.Fprintf(c.cn, "%s %s\r\n", tag, line); err != nil {
		return nil, err
	}
	var untagged []string
	for {
		lineText, err := c.r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		lineText = strings.TrimRight(lineText, "\r\n")
		if strings.HasPrefix(lineText, "* ") {
			// literal bodies: "* 5 FETCH (BODY[TEXT] {1234}" followed by the
			// literal bytes and a closing ")" line.
			if idx := strings.Index(lineText, "{"); idx >= 0 {
				close := strings.Index(lineText[idx:], "}")
				if close > 0 {
					nStr := lineText[idx+1 : idx+close]
					if n, err := strconv.Atoi(nStr); err == nil && n >= 0 && n <= (1<<22) {
						literal := make([]byte, n)
						if _, err := io.ReadFull(c.r, literal); err != nil {
							return nil, err
						}
						tail, err := c.r.ReadString('\n')
						if err != nil {
							return nil, err
						}
						lineText = lineText + "\n" + string(literal) + " " + strings.TrimRight(tail, "\r\n")
					}
				}
			}
			untagged = append(untagged, lineText)
			continue
		}
		if strings.HasPrefix(lineText, tag+" ") {
			status := strings.TrimPrefix(lineText, tag+" ")
			if !strings.HasPrefix(strings.ToUpper(status), "OK") {
				return untagged, fmt.Errorf("IMAP %s", status)
			}
			return untagged, nil
		}
	}
}

func (c *imapConn) Login(user, pass string) error {
	_, err := c.command("LOGIN " + imapQuote(user) + " " + imapQuote(pass))
	return err
}

func (c *imapConn) Select(folder string) ([]string, error) {
	return c.command("SELECT " + imapQuote(folder))
}

func (c *imapConn) Search(criteria string) ([]string, error) {
	return c.command("SEARCH " + criteria)
}

func (c *imapConn) Fetch(ids string) ([]string, error) {
	return c.command("FETCH " + ids + " BODY.PEEK[TEXT]")
}

func (c *imapConn) Logout() {
	_, _ = c.command("LOGOUT")
	_ = c.cn.Close()
}

func imapQuote(s string) string {
	return "\"" + strings.ReplaceAll(s, "\"", "\\\"") + "\""
}

func lastSeqSet(lines []string) string {
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(lines[i], "* SEARCH ") {
			seq := strings.TrimSpace(strings.TrimPrefix(lines[i], "* SEARCH "))
			if seq != "" {
				return seq
			}
		}
	}
	return ""
}

func imapExtractID(line string) string {
	line = strings.TrimPrefix(line, "* ")
	if idx := strings.Index(line, " "); idx > 0 {
		return line[:idx]
	}
	return ""
}

func imapExtractBody(line string) string {
	idx := strings.Index(line, "\n")
	if idx < 0 {
		return ""
	}
	line = line[idx+1:]
	if i := strings.LastIndex(line, ") "); i >= 0 {
		line = line[:i]
	}
	return strings.TrimSpace(line)
}

// FetchMails implements PickupProvider.
func (i *IMAPPickup) FetchMails(ctx context.Context, since time.Time) ([]Mail, error) {
	conn, err := imapDial()
	if err != nil {
		return nil, fmt.Errorf("IMAP 连接失败: %v", err)
	}
	defer conn.Logout()
	if err := conn.Login(i.Email, i.Password); err != nil {
		return nil, fmt.Errorf("IMAP 登录失败: %v", err)
	}
	var out []Mail
	sinceClause := ""
	if !since.IsZero() {
		sinceClause = " SINCE " + since.UTC().Format("02-Jan-2006")
	}
	for _, folder := range []string{"INBOX", "Junk"} {
		if _, err := conn.Select(folder); err != nil {
			continue
		}
		idsRaw, err := conn.Search(`FROM "openai"` + sinceClause)
		if err != nil {
			continue
		}
		seq := lastSeqSet(idsRaw)
		if seq == "" {
			continue
		}
		bodies, err := conn.Fetch(seq)
		if err != nil {
			continue
		}
		for _, b := range bodies {
			body := imapExtractBody(b)
			if body == "" {
				continue
			}
			out = append(out, Mail{
				ID:      fmt.Sprintf("%s-%s", folder, imapExtractID(b)),
				From:    "openai",
				Body:    StripHTMLTags(body),
				Subject: "",
			})
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Outlook Web 会话取件
// ---------------------------------------------------------------------------

// OutlookWebPickup searches mail via substrate.office.com using the M.C session
// token (the account's token field).
type OutlookWebPickup struct {
	Email string
	Token string
	Proxy string
}

const outlookSearchAPI = "https://substrate.office.com/search/api/v2/query"

func (o *OutlookWebPickup) FetchMails(ctx context.Context, since time.Time) ([]Mail, error) {
	payload := map[string]any{
		"Cvid":     "00000000-0000-0000-0000-000000000000",
		"Scenario": map[string]any{"Name": "owa.react"},
		"TimeZone": "UTC",
		"Query": map[string]any{
			"QueryString": "from:noreply@openai.com OR from:noreply@tm.openai.com",
			"Top":         10,
		},
	}
	raw, _ := json.Marshal(payload)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if o.Proxy != "" {
		if pu, err := normalizeProxyURL(o.Proxy); err == nil {
			transport.Proxy = http.ProxyURL(pu)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, outlookSearchAPI, strings.NewReader(string(raw)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-OWA-CANARY", o.Token)
	resp, err := (&http.Client{Transport: transport, Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("Outlook Web 搜索失败 %d", resp.StatusCode)
	}
	var data struct {
		Value []struct {
			ID      string `json:"id"`
			Subject string `json:"subject"`
			From    struct {
				EmailAddress struct {
					Address string `json:"address"`
				} `json:"emailAddress"`
			} `json:"from"`
			ReceivedDateTime string `json:"receivedDateTime"`
		} `json:"value"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, err
	}
	var out []Mail
	for _, v := range data.Value {
		received, _ := time.Parse(time.RFC3339, v.ReceivedDateTime)
		out = append(out, Mail{ID: v.ID, From: v.From.EmailAddress.Address, Subject: v.Subject, ReceivedAt: received})
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// iCloud show-link 取件
// ---------------------------------------------------------------------------

// ICloudShowPickup GETs the account's own 取件链接
// (http://icloudapi.xyz/show/<encoded>/<email>) and extracts the code.
type ICloudShowPickup struct {
	Email   string
	ShowURL string
	Proxy   string
}

func (c *ICloudShowPickup) FetchMails(ctx context.Context, since time.Time) ([]Mail, error) {
	if c.ShowURL == "" {
		return nil, fmt.Errorf("iCloud 账号缺少取件链接 (show_url)")
	}
	resp, raw, err := httpGetWithProxy(ctx, c.ShowURL, c.Proxy, 20*time.Second, map[string]string{
		"Accept": "application/json, text/html, */*",
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("iCloud 取件链接返回 %d", resp.StatusCode)
	}
	text := string(raw)
	var out []Mail
	var parsed any
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal(raw, &parsed); err == nil {
			var bodies []string
			collectBodyStrings(parsed, &bodies)
			for _, b := range bodies {
				out = append(out, Mail{From: "openai", Body: b})
			}
		}
	}
	if len(out) == 0 {
		out = append(out, Mail{From: "openai", Body: text})
	}
	return out, nil
}

func collectBodyStrings(obj any, out *[]string) {
	switch node := obj.(type) {
	case map[string]any:
		if s, ok := node["body"].(string); ok && s != "" {
			*out = append(*out, s)
			return
		}
		for _, v := range node {
			collectBodyStrings(v, out)
		}
	case []any:
		for _, item := range node {
			collectBodyStrings(item, out)
		}
	}
}

// ---------------------------------------------------------------------------
// YYDS 临时邮箱取件
// ---------------------------------------------------------------------------

// YYDSMailPickup fetches mails from the YYDS Mail API with a mail_token.
type YYDSMailPickup struct {
	Token string
	Proxy string
	Base  string
}

const yydsAPIBase = "https://maliapi.215.im/v1"

func (y *YYDSMailPickup) FetchMails(ctx context.Context, since time.Time) ([]Mail, error) {
	base := y.Base
	if base == "" {
		base = yydsAPIBase
	}
	u := strings.TrimRight(base, "/") + "/emails"
	resp, raw, err := httpGetWithProxy(ctx, u, y.Proxy, 15*time.Second, map[string]string{
		"Authorization": "Bearer " + y.Token,
		"Accept":        "application/json",
	})
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("YYDS 邮件接口返回 %d", resp.StatusCode)
	}
	var data struct {
		Data []struct {
			ID        string `json:"id"`
			From      string `json:"from"`
			Subject   string `json:"subject"`
			Content   string `json:"content"`
			CreatedAt string `json:"created_at"`
		} `json:"data"`
		Emails []struct {
			ID        string `json:"id"`
			From      string `json:"from"`
			Subject   string `json:"subject"`
			Content   string `json:"content"`
			CreatedAt string `json:"created_at"`
		} `json:"emails"`
	}
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, err
	}
	var out []Mail
	appendList := func(list []struct {
		ID        string `json:"id"`
		From      string `json:"from"`
		Subject   string `json:"subject"`
		Content   string `json:"content"`
		CreatedAt string `json:"created_at"`
	}) {
		for _, v := range list {
			out = append(out, Mail{ID: v.ID, From: v.From, Subject: v.Subject, Body: v.Content, ReceivedAt: parseFlexOrZero(v.CreatedAt)})
		}
	}
	appendList(data.Data)
	appendList(data.Emails)
	return out, nil
}

// ---------------------------------------------------------------------------
// Nerver 取件 (cha.nerver.cc) — ported from codex microsoft_graph_provider.py
// ---------------------------------------------------------------------------

// NerverPickup fetches INBOX + Junk via the cha.nerver.cc API using the
// full "email----password----clientid----token" line embedded in the
// account record.  The rotation is split evenly: half the time INBOX,
// half the time Junk, so verification codes landing in either folder
// are caught.
type NerverPickup struct {
	Email    string
	Password string
	ClientID string
	Token    string
	Client   *http.Client

	lineOnce sync.Once
	line     string
}

const nerverAPIBase = "https://cha.nerver.cc/api/v1"

func (n *NerverPickup) buildLine() {
	n.line = strings.Join([]string{n.Email, n.Password, n.ClientID, n.Token}, "----")
}

// fetchFolder calls the Nerver API for a single folder and returns the
// parsed mail slice (never nil).
func (n *NerverPickup) fetchFolder(ctx context.Context, folder string) ([]Mail, error) {
	payload := map[string]any{"line": n.line, "folder": folder, "limit": 30}
	mails, err := postJSONForMails(ctx, n.Client, nerverAPIBase+"/inbox", payload)
	if err != nil {
		return nil, err
	}
	// 列表接口只带 snippet；对疑似目标邮件再拉一次正文。
	for i := range mails {
		m := mails[i]
		if !isOpenAIMail(m) {
			continue
		}
		if ExtractVerificationCode(m.Subject+"\n"+m.Body) != "" {
			continue
		}
		detail, err := postJSON(ctx, n.Client, nerverAPIBase+"/inbox/message", map[string]any{
			"line": n.line, "folder": folder, "uid": m.ID,
		})
		if err != nil {
			continue
		}
		text, _ := detail["text"].(string)
		html, _ := detail["html"].(string)
		body := text
		if html != "" {
			body = html
		}
		if body != "" {
			mails[i].Body = m.Body + "\n" + body
		}
	}
	return mails, nil
}

func (n *NerverPickup) FetchMails(ctx context.Context, since time.Time) ([]Mail, error) {
	if n.Email == "" || n.Password == "" || n.ClientID == "" || n.Token == "" {
		return nil, fmt.Errorf("Nerver 缺少完整取件串（email----password----clientid----token）")
	}
	n.lineOnce.Do(n.buildLine)

	// 一半时间从 INBOX 取件，一半时间从 Junk 取件。
	inboxMails, inboxErr := n.fetchFolder(ctx, "INBOX")
	junkMails, junkErr := n.fetchFolder(ctx, "Junk")

	// 合并去重（uid 相同视为同一封邮件）。
	seen := map[string]bool{}
	var out []Mail
	for _, m := range inboxMails {
		if m.ID != "" {
			seen[m.ID] = true
		}
		out = append(out, m)
	}
	for _, m := range junkMails {
		if m.ID != "" && seen[m.ID] {
			continue
		}
		if m.ID != "" {
			seen[m.ID] = true
		}
		out = append(out, m)
	}

	// 返回首个非 nil 的错误（INBOX 优先），便于日志定位问题。
	if inboxErr != nil {
		return out, inboxErr
	}
	return out, junkErr
}

// ---------------------------------------------------------------------------
// 寻游取件 (xunmail.cn) — ported from codex _fetch_xunmail_messages
// ---------------------------------------------------------------------------

// XunyouPickup polls https://www.xunmail.cn/api/graph/mail-all with the
// account's email + client_id + refresh_token.
type XunyouPickup struct {
	Email    string
	ClientID string
	Token    string // refresh_token
	Client   *http.Client
}

const xunyouAPIURL = "https://www.xunmail.cn/api/graph/mail-all"

func (x *XunyouPickup) FetchMails(ctx context.Context, since time.Time) ([]Mail, error) {
	if x.Email == "" || x.ClientID == "" || x.Token == "" {
		return nil, fmt.Errorf("寻游缺少 email、client_id 或 refresh_token，无法取件")
	}
	payload := map[string]any{
		"email":           x.Email,
		"client_id":       x.ClientID,
		"refresh_token":   x.Token,
		"mailbox":         "INBOX",
		"top":             25,
		"db_lookup_scope": "web",
	}
	data, err := postJSON(ctx, x.Client, xunyouAPIURL, payload)
	if err != nil {
		return nil, err
	}
	if success, ok := data["success"].(bool); ok && !success {
		msg, _ := data["message"].(string)
		if msg == "" {
			if e2, ok2 := data["error"].(string); ok2 {
				msg = e2
			}
		}
		if msg != "" {
			return nil, fmt.Errorf("寻游取件失败: %s", msg)
		}
	}
	rawMails, ok := data["mails"].([]any)
	if !ok {
		if single, isMap := data["mails"].(map[string]any); isMap {
			rawMails = []any{single}
		} else {
			return nil, nil
		}
	}
	out := make([]Mail, 0, len(rawMails))
	for _, raw := range rawMails {
		mailMap, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		body := str(mailMap, "body")
		if body == "" {
			body = str(mailMap, "fullContent")
		}
		if body == "" {
			body = str(mailMap, "content")
		}
		if body == "" {
			body = str(mailMap, "text")
		}
		from := str(mailMap, "from_email")
		if from == "" {
			from = str(mailMap, "from")
		}
		if from == "" {
			from = str(mailMap, "sender")
		}
		date := str(mailMap, "date")
		if date == "" {
			date = str(mailMap, "receivedDateTime")
		}
		out = append(out, Mail{
			ID:         str(mailMap, "id"),
			From:       from,
			Subject:    str(mailMap, "subject"),
			Body:       body,
			ReceivedAt: parseFlexOrZero(date),
		})
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// AC 授权码取件 (ac.getmodel.net /api/redeem/<resultToken>/mail/latest)
// ---------------------------------------------------------------------------

const acRedeemDefaultEndpoint = "https://ac.getmodel.net"

// ACLatestPickup resolves the mailbox by calling the AC redeem service's
// /api/redeem/<result_token>/mail/latest endpoint with the admin cookie.
type ACLatestPickup struct {
	ResultToken   string
	Cookie        string // e.g. card_exchange_admin=...
	Authorization string // optional bearer/authorization header value
	Endpoint      string // default https://ac.getmodel.net
	Client        *http.Client
}

type acLatestResponse struct {
	Email             string          `json:"email"`
	Code              json.RawMessage `json:"code"`
	RetryAfterSeconds *int64          `json:"retryAfterSeconds"`
	Message           struct {
		UID         any    `json:"uid"`
		Subject     string `json:"subject"`
		From        string `json:"from"`
		Date        string `json:"date"`
		Text        string `json:"text"`
		HTML        string `json:"html"`
		TextPreview string `json:"textPreview"`
	} `json:"message"`
}

func (p acLatestResponse) verificationCode() string {
	raw := bytes.TrimSpace(p.Code)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return strings.TrimSpace(text)
	}
	var number json.Number
	if err := json.Unmarshal(raw, &number); err == nil {
		return strings.TrimSpace(number.String())
	}
	return strings.Trim(string(raw), `"`)
}

func (p acLatestResponse) messageBody() string {
	if text := strings.TrimSpace(p.Message.Text); text != "" {
		return text
	}
	if html := strings.TrimSpace(p.Message.HTML); html != "" {
		return StripHTMLTags(html)
	}
	return strings.TrimSpace(p.Message.TextPreview)
}

func (p acLatestResponse) emptyMailbox() bool {
	if p.verificationCode() != "" {
		return false
	}
	body := p.messageBody()
	if strings.Contains(body, "没有可读取的邮件") {
		return true
	}
	if strings.TrimSpace(body) != "" {
		return false
	}
	switch v := p.Message.UID.(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(v) == ""
	case float64:
		return v == 0
	default:
		return strings.TrimSpace(fmt.Sprint(v)) == ""
	}
}

func (p acLatestResponse) mailID() string {
	switch v := p.Message.UID.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(v)
	case float64:
		if v == 0 {
			return ""
		}
		return strconv.FormatInt(int64(v), 10)
	default:
		id := strings.TrimSpace(fmt.Sprint(v))
		if id == "" || id == "<nil>" {
			return ""
		}
		return id
	}
}

func (a *ACLatestPickup) FetchMails(ctx context.Context, since time.Time) ([]Mail, error) {
	if a.ResultToken == "" {
		return nil, fmt.Errorf("AC 取件缺少 resultToken（兑换令牌）")
	}
	endpoint := a.Endpoint
	if endpoint == "" {
		endpoint = acRedeemDefaultEndpoint
	}
	client := a.Client
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	url := fmt.Sprintf("%s/api/redeem/%s/mail/latest", strings.TrimRight(endpoint, "/"), a.ResultToken)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Referer", endpoint+"/")
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/148.0.0.0 Safari/537.36")
	if a.Cookie != "" {
		req.Header.Set("Cookie", a.Cookie)
	}
	if a.Authorization != "" {
		req.Header.Set("Authorization", a.Authorization)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("AC 取件请求失败: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var parsed acLatestResponse
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("AC 取件响应解析失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("AC 取件返回状态 %d", resp.StatusCode)
	}
	if parsed.emptyMailbox() {
		return []Mail{}, nil
	}

	body := parsed.messageBody()
	if code := parsed.verificationCode(); code != "" && !isBlacklistedCode(code) {
		body = fmt.Sprintf("验证码: %s\n%s", code, body)
	}
	return []Mail{{
		ID:         parsed.mailID(),
		From:       parsed.Message.From,
		Subject:    parsed.Message.Subject,
		Body:       body,
		ReceivedAt: parseFlexOrZero(parsed.Message.Date),
	}}, nil
}

// ---------------------------------------------------------------------------
// shared JSON POST helpers for Nerver / 寻游 providers
// ---------------------------------------------------------------------------

func postJSON(ctx context.Context, client *http.Client, url string, payload map[string]any) (map[string]any, error) {
	buf, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, brief(raw))
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("响应非 JSON: %s", brief(raw))
	}
	return out, nil
}

// postJSONForMails posts to the Nerver inbox API and converts messages.
func postJSONForMails(ctx context.Context, client *http.Client, url string, payload map[string]any) ([]Mail, error) {
	data, err := postJSON(ctx, client, url, payload)
	if err != nil {
		return nil, err
	}
	if ok, exists := data["ok"].(bool); exists && !ok {
		reason, _ := data["reason"].(string)
		return nil, fmt.Errorf("接口返回失败: %s", reason)
	}
	messages, _ := data["messages"].([]any)
	out := make([]Mail, 0, len(messages))
	for _, item := range messages {
		mailMap, ok := item.(map[string]any)
		if !ok {
			continue
		}
		out = append(out, Mail{
			ID:         str(mailMap, "uid"),
			From:       str(mailMap, "from"),
			Subject:    str(mailMap, "subject"),
			Body:       str(mailMap, "snippet"), // 列表接口不返回正文，snippet 先垫底
			ReceivedAt: parseFlexOrZero(str(mailMap, "date")),
		})
	}
	return out, nil
}
