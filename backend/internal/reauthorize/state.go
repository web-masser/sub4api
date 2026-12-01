// Package reauthorize implements an isolated "重新授权" (reauthorize) feature for
// OpenAI-platform OAuth accounts, ported from the codex 注册机 auto-auth/pickup
// flows. It lives in its own package so upstream sub2api iterations do not
// collide with the feature files: runtime state (global config, phone pool) is
// persisted as JSON under the app data dir, and per-account pickup/log state is
// kept in the account's `extra` JSONB map.
package reauthorize

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/MACOS-DO/sub4api/internal/setup"
)

// DefaultAutoReauthConcurrency is the safe default for 401 auto-reauth
// sessions. The value can be changed from the admin account page.
const DefaultAutoReauthConcurrency = 5

const (
	// MethodPasswordTOTP is an internal login method for accounts that have a
	// stored password plus a Base32 TOTP 2FA secret. It is not a mailbox pickup
	// provider; the TOTP code is used after password verification.
	MethodPasswordTOTP = "password_totp"
	GroupPasswordTOTP  = "2fa"
)

// ---------------------------------------------------------------------------
// Global models & persistence
// ---------------------------------------------------------------------------

// Config holds the global reconnect (reauthorize) settings. It is persisted as
// reauthorize_config.json under the app data dir so operators can tune it from
// the 手机管理 / 重新授权 pages without touching upstream code.
type Config struct {
	// OAuthIssuer is the OpenAI auth issuer used by the auto-auth flow.
	OAuthIssuer string `json:"oauth_issuer"`
	// OAuthClientID is the OAuth client id (Codex CLI style app_xxx).
	OAuthClientID string `json:"oauth_client_id"`
	// OAuthRedirectURI is the OAuth redirect URI used by the flow.
	OAuthRedirectURI string `json:"oauth_redirect_uri"`
	// OTPTimeoutSec bounds how long the flow waits for an email OTP.
	OTPTimeoutSec int `json:"otp_timeout_sec"`
	// PhonePoolMaxUsage is how many times a phone number may be used before it
	// is quarantined.
	PhonePoolMaxUsage int `json:"phone_pool_max_usage"`
	// PhoneCooldownSec is the per-number cooldown between uses.
	PhoneCooldownSec int `json:"phone_cooldown_sec"`
	// AddPhoneMaxAttempts bounds the add-phone retry loop per account.
	AddPhoneMaxAttempts int `json:"add_phone_max_attempts"`
	// FailOnPhoneVerification: when true accounts that require phone
	// verification are marked failed immediately instead of using the pool.
	FailOnPhoneVerification bool `json:"fail_on_phone_verification"`
	// PhonePoolText is the "phone----sms_url" pool literal (one per line).
	PhonePoolText string `json:"phone_pool_text"`
	// SMSActivateAPIURL / SMSActivateAPIKey configure sms-activate style auto
	// purchase of phone numbers when the pool is empty.
	SMSActivateAPIURL string `json:"sms_activate_api_url"`
	SMSActivateAPIKey string `json:"sms_activate_api_key"`
	// SMSActivateCountryID / SMSActivateOperatorID are passed to getNumber.
	SMSActivateCountryID  int `json:"sms_activate_country_id"`
	SMSActivateOperatorID int `json:"sms_activate_operator_id"`
	// SMSAPIConfig configures the api.cc-style auto-purchase API
	// (POST {BaseURL}/api/v1/buy/create returns list[].tel + list[].api).
	SMSAPIBaseURL        string `json:"sms_api_base_url"`
	SMSAPIToken          string `json:"sms_api_token"`
	SMSAPIAppID          int    `json:"sms_api_app_id"`
	SMSAPIType           int    `json:"sms_api_type"`
	SMSAPIExpiry         int    `json:"sms_api_expiry"`
	SMSAPIBuyCount       int    `json:"sms_api_buy_count"`
	SMSAPIMinBuyInterval int    `json:"sms_api_min_buy_interval_sec"`
	// DefaultProxy is the fallback proxy (host:port[:user:pass]) used when an
	// account has no proxy bound.
	DefaultProxy string `json:"default_proxy"`
	// RequestTimeoutSec bounds each internal HTTP request.
	RequestTimeoutSec int `json:"request_timeout_sec"`
	// AutoReauthConcurrency is the number of 401 auto-reauth sessions allowed
	// to run at once. Values below 1 fall back to the default.
	AutoReauthConcurrency int `json:"auto_reauth_concurrency"`
	// MicrosoftPickupChain is the ordered Microsoft mailbox rotation
	// (取件顺序 + 取件时长): Nerver → 寻游 → Graph by default, each 20s so one
	// round totals 60s. Nerver itself queries INBOX and Junk in parallel per
	// polling window, so its configured window remains one half of the Nerver
	// allocation rather than being split into two separate chain entries.
	MicrosoftPickupChain []PickupChainStep `json:"microsoft_pickup_chain"`
	// PickupRepeatRounds is how many extra full rotations run when one round
	// (sum of enabled durations) yields no code ("超过60s重复一次").
	PickupRepeatRounds int `json:"pickup_repeat_rounds"`
	// OAuthPasswordLoginMode decides what the flow does when the auth server
	// answers the email step with the password page. "email_otp" (default)
	// requests a passwordless email OTP directly (直接邮箱验证码, no password
	// login); "password" submits the stored account password as before.
	OAuthPasswordLoginMode string `json:"oauth_password_login_mode"`
}

// DefaultConfig returns the defaults matching the codex 注册机 config.json.
func DefaultConfig() Config {
	return Config{
		OAuthIssuer:             "https://auth.openai.com",
		OAuthClientID:           "app_EMoamEEZ73f0CkXaXp7hrann",
		OAuthRedirectURI:        "http://localhost:1455/auth/callback",
		OTPTimeoutSec:           120,
		PhonePoolMaxUsage:       10,
		PhoneCooldownSec:        300,
		AddPhoneMaxAttempts:     3,
		FailOnPhoneVerification: true,
		RequestTimeoutSec:       30,
		AutoReauthConcurrency:   DefaultAutoReauthConcurrency,
		MicrosoftPickupChain:    DefaultPickupChain(),
		PickupRepeatRounds:      1,
		OAuthPasswordLoginMode:  "email_otp",
	}
}

// ---------------------------------------------------------------------------
// File-backed stores
// ---------------------------------------------------------------------------

// store is a tiny JSON file store with an in-memory lock. All reauthorize
// runtime state is persisted under DataDir() so restarts survive.
type store[T any] struct {
	mu   sync.Mutex
	path string
	data T
	// loadOnce guards that the first Load actually reads from disk.
	loaded bool
}

func dataFilePath(name string) string {
	return filepath.Join(setup.GetDataDir(), name)
}

// load reads the JSON file into s.data when it has not been loaded yet; missing
// files are treated as the zero value.
func (s *store[T]) load() T {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.loaded {
		s.loaded = true
		raw, err := os.ReadFile(s.path)
		if err == nil && len(raw) > 0 {
			_ = json.Unmarshal(raw, &s.data)
		}
	}
	return s.data
}

// snapshot returns the current value (loading from disk on first access).
func (s *store[T]) snapshot() T {
	return s.load()
}

// save writes s.data to disk atomically (tmp + rename).
func (s *store[T]) save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, err := json.MarshalIndent(&s.data, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// mutate loads, applies fn to the value, persists, and returns the new value.
func (s *store[T]) mutate(fn func(v *T)) (T, error) {
	v := s.load()
	fn(&v)
	s.data = v
	if err := s.save(); err != nil {
		return v, err
	}
	return v, nil
}

// ---------------------------------------------------------------------------
// Per-account pickup info
// ---------------------------------------------------------------------------

// PickupInfo is the parsed per-account 取件信息, generally kept in the
// account's `extra` map under "pickup_info" (and "pickup_method").
//
//   - Microsoft 账号: "email----password----clientid----token"
//   - iCloud 账号:    "email----http://icloudapi.xyz/show/<encoded>/<email>"
//   - AC 授权码:      resultToken（如 card_1847_xxx）
//   - 2FA 账号:       "email----password----BASE32_TOTP_SECRET"
type PickupInfo struct {
	Email      string `json:"email"`
	Password   string `json:"password"`
	ClientID   string `json:"client_id"`
	Token      string `json:"token"`
	ShowURL    string `json:"show_url"`
	YYDSToken  string `json:"yyds_token,omitempty"`
	TotpSecret string `json:"totp_secret,omitempty"`
	// ResultToken is the AC 兑换令牌 (ac_latest 取件用)。
	ResultToken string `json:"result_token,omitempty"`
	// ACCookie / ACAuthorization are runtime-only AC request credentials
	// resolved from settings/env; they are never persisted with the account.
	ACCookie        string `json:"-"`
	ACAuthorization string `json:"-"`
}

// ParsePickupInfo splits a "----" separated pickup string for a method group.
func ParsePickupInfo(group, text string) PickupInfo {
	if text == "" {
		return PickupInfo{}
	}
	parts := strings.Split(text, "----")
	var info PickupInfo
	switch group {
	case "icloud":
		if len(parts) >= 1 {
			info.Email = strings.TrimSpace(parts[0])
		}
		if len(parts) >= 2 {
			info.ShowURL = strings.TrimSpace(parts[1])
		}
	case "temp":
		if len(parts) >= 1 {
			info.Email = strings.TrimSpace(parts[0])
		}
		if len(parts) >= 2 {
			info.YYDSToken = strings.TrimSpace(parts[1])
		}
	case "ac":
		// 兼容 "resultToken" 与 "email----resultToken" 两种写法。
		if len(parts) >= 2 {
			info.Email = strings.TrimSpace(parts[0])
			info.ResultToken = strings.TrimSpace(parts[1])
		} else {
			info.ResultToken = strings.TrimSpace(text)
		}
		info.Token = info.ResultToken
	case GroupPasswordTOTP, "totp":
		if len(parts) >= 1 {
			info.Email = strings.TrimSpace(parts[0])
		}
		if len(parts) >= 2 {
			info.Password = strings.TrimSpace(parts[1])
		}
		if len(parts) >= 3 {
			if secret, err := NormalizeTotpSecret(parts[2]); err == nil {
				info.TotpSecret = secret
			} else {
				info.TotpSecret = strings.TrimSpace(parts[2])
			}
		}
	default: // microsoft
		if len(parts) >= 1 {
			info.Email = strings.TrimSpace(parts[0])
		}
		if len(parts) >= 2 {
			info.Password = strings.TrimSpace(parts[1])
		}
		if len(parts) >= 3 {
			info.ClientID = strings.TrimSpace(parts[2])
		}
		if len(parts) >= 4 {
			info.Token = strings.TrimSpace(parts[3])
		}
	}
	return info
}

// String serializes the info back to the "----" stored format.
func (p PickupInfo) String(group string) string {
	switch group {
	case "icloud":
		return strings.Join([]string{p.Email, p.ShowURL}, "----")
	case "temp":
		return strings.Join([]string{p.Email, p.YYDSToken}, "----")
	case "ac":
		if p.Email != "" {
			return strings.Join([]string{p.Email, p.ResultToken}, "----")
		}
		return p.ResultToken
	case GroupPasswordTOTP, "totp":
		return strings.Join([]string{p.Email, p.Password, p.TotpSecret}, "----")
	default:
		return strings.Join([]string{p.Email, p.Password, p.ClientID, p.Token}, "----")
	}
}
