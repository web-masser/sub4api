package reauthorize

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// SMSActivateClient buys phone numbers from sms-activate style APIs and the
// api.cc-style /api/v1/buy/create API (both supported by the codex 注册机). The
// bought entry carries a ready-to-use 取码 URL (list[].api) so the flow can poll
// it with the rest of the phone pool.
type SMSActivateClient struct {
	cfg  Config
	logf func(string, ...any)
}

// NewSMSActivateClient returns an SMS purchase client bound to the config.
func NewSMSActivateClient(cfg Config, logf func(string, ...any)) *SMSActivateClient {
	return &SMSActivateClient{cfg: cfg, logf: logf}
}

func (c *SMSActivateClient) log(format string, args ...any) {
	if c.logf != nil {
		c.logf(format, args...)
	}
}

// BuyNumber tries the api.cc style API first (it returns a pollable 取码 URL
// which is exactly what the pool needs), then falls back to sms-activate.
func (c *SMSActivateClient) BuyNumber(ctx context.Context) (PhoneEntry, error) {
	if c.cfg.SMSAPIBaseURL != "" && c.cfg.SMSAPIToken != "" && c.cfg.SMSAPIAppID > 0 {
		entry, err := c.buyViaAPICC(ctx)
		if err == nil {
			return entry, nil
		}
		c.log("[SMS-API] api.cc 风格 /buy/create 购买失败: %v", err)
	}
	if c.cfg.SMSActivateAPIURL != "" && c.cfg.SMSActivateAPIKey != "" {
		return c.buyViaSMSActivate(ctx)
	}
	return PhoneEntry{}, fmt.Errorf("未配置任何号码购买 API（SMS-API 或 SMS-Activate）")
}

// buyViaAPICC implements POST {base}/api/v1/buy/create with
// body {app_id, num, type, expiry, token}; the response data.list[] carries
// {tel, api} where api is the 取码 URL.
func (c *SMSActivateClient) buyViaAPICC(ctx context.Context) (PhoneEntry, error) {
	base := strings.TrimRight(c.cfg.SMSAPIBaseURL, "/")
	body := map[string]any{
		"token":  c.cfg.SMSAPIToken,
		"app_id": c.cfg.SMSAPIAppID,
		"num":    c.cfg.SMSAPIBuyCount,
		"type":   c.cfg.SMSAPIType,
		"expiry": c.cfg.SMSAPIExpiry,
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v1/buy/create", jsonBody(body))
	if err != nil {
		return PhoneEntry{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return PhoneEntry{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		return PhoneEntry{}, fmt.Errorf("/buy/create HTTP %d: %s", resp.StatusCode, brief(raw))
	}
	var parsed struct {
		Ok   bool   `json:"ok"`
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			List []struct {
				Tel string `json:"tel"`
				API string `json:"api"`
			} `json:"list"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return PhoneEntry{}, fmt.Errorf("/buy/create 响应解析失败: %v (%s)", err, brief(raw))
	}
	if !parsed.Ok || len(parsed.Data.List) == 0 {
		return PhoneEntry{}, fmt.Errorf("/buy/create 返回失败: code=%d msg=%s", parsed.Code, parsed.Msg)
	}
	item := parsed.Data.List[0]
	phone := strings.TrimPrefix(strings.TrimSpace(item.Tel), "+")
	if phone == "" {
		return PhoneEntry{}, fmt.Errorf("/buy/create 返回空号码")
	}
	return PhoneEntry{Phone: phone, SMSURL: strings.TrimSpace(item.API), FromAPI: true}, nil
}

// buyViaSMSActivate implements the sms-activate handler_api.php contract:
// getNumber returns "ACCESS_NUMBER:<id>:<number>". The entry is polled through
// getStatus (returns "STATUS_OK:<code>") when no explicit 取码 URL is available.
func (c *SMSActivateClient) buyViaSMSActivate(ctx context.Context) (PhoneEntry, error) {
	params := url.Values{}
	params.Set("api_key", c.cfg.SMSActivateAPIKey)
	params.Set("action", "getNumber")
	params.Set("service", "ot")
	if c.cfg.SMSActivateCountryID > 0 {
		params.Set("country", strconv.Itoa(c.cfg.SMSActivateCountryID))
	}
	if c.cfg.SMSActivateOperatorID > 0 {
		params.Set("operator", strconv.Itoa(c.cfg.SMSActivateOperatorID))
	}
	text, err := c.smsActivateCall(ctx, params)
	if err != nil {
		return PhoneEntry{}, err
	}
	if !strings.HasPrefix(text, "ACCESS_NUMBER:") {
		return PhoneEntry{}, fmt.Errorf("sms-activate getNumber 失败: %s", brief([]byte(text)))
	}
	parts := strings.SplitN(text, ":", 3)
	if len(parts) < 3 {
		return PhoneEntry{}, fmt.Errorf("sms-activate getNumber 响应格式异常: %s", brief([]byte(text)))
	}
	return PhoneEntry{
		Phone:   strings.TrimPrefix(strings.TrimSpace(parts[2]), "+"),
		OrderID: strings.TrimSpace(parts[1]),
		FromAPI: true,
	}, nil
}

func (c *SMSActivateClient) smsActivateCall(ctx context.Context, params url.Values) (string, error) {
	base := strings.TrimRight(c.cfg.SMSActivateAPIURL, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"?"+params.Encode(), nil)
	if err != nil {
		return "", err
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("sms-activate HTTP %d: %s", resp.StatusCode, brief(raw))
	}
	return string(raw), nil
}

// GetSMSCodeFromSMSActivate polls an sms-activate order until the code arrives
// (STATUS_OK:<code>) or the timeout elapses.
func (c *SMSActivateClient) GetSMSCodeFromSMSActivate(ctx context.Context, orderID string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		params := url.Values{}
		params.Set("api_key", c.cfg.SMSActivateAPIKey)
		params.Set("action", "getStatus")
		params.Set("id", orderID)
		text, err := c.smsActivateCall(ctx, params)
		if err == nil {
			if strings.HasPrefix(text, "STATUS_OK:") {
				code := strings.TrimSpace(strings.TrimPrefix(text, "STATUS_OK:"))
				if len(code) == 6 {
					return code, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
	return "", fmt.Errorf("sms-activate 等待验证码超时 (%ds)", int(timeout.Seconds()))
}

// SmsActivateSettle confirms (ACCESS_ACTIVATION) or cancels (status 8) an order.
func (c *SMSActivateClient) SmsActivateSettle(ctx context.Context, orderID string, confirm bool) {
	params := url.Values{}
	params.Set("api_key", c.cfg.SMSActivateAPIKey)
	params.Set("action", "setStatus")
	params.Set("id", orderID)
	if confirm {
		params.Set("status", "6") // ACCESS_ACTIVATION: 已收到验证码并提交，确认扣费
	} else {
		params.Set("status", "8") // cancel
	}
	_, _ = c.smsActivateCall(ctx, params)
}

func jsonBody(v any) io.Reader {
	raw, _ := json.Marshal(v)
	return strings.NewReader(string(raw))
}

func brief(raw []byte) string {
	s := strings.TrimSpace(string(raw))
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
