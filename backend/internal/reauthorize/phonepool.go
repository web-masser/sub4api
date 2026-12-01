package reauthorize

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Phone pool state (ported from codex 注册机 PhonePool + SMS 接码逻辑)
// ---------------------------------------------------------------------------

// PhoneEntry is a source phone: a number plus the URL that returns its SMS text
// (the codex pool format is "phone----sms_url").
type PhoneEntry struct {
	Phone   string `json:"phone"`
	SMSURL  string `json:"sms_url,omitempty"`
	FromAPI bool   `json:"from_api,omitempty"`
	OrderID string `json:"order_id,omitempty"` // SMS-Activate getNumber id
	Used    int    `json:"used"`
}

// BannedPhone records why a phone was quarantined and until when (empty = permanent).
type BannedPhone struct {
	Reason   string `json:"reason"`
	BannedAt string `json:"banned_at"`
	UnbanAt  string `json:"unban_at,omitempty"`
}

// PhonePoolState is the persisted phone pool (reauthorize_phones.json).
type PhonePoolState struct {
	Entries     []PhoneEntry           `json:"entries"`
	Used        map[string]int         `json:"used"`         // phone -> total allocations
	Banned      map[string]BannedPhone `json:"banned"`       // phone -> ban info
	LastUsed    map[string]time.Time   `json:"last_used"`    // phone -> last allocation
	PurchasedAt map[string]time.Time   `json:"purchased_at"` // api phone -> when bought
	SourcesText string                 `json:"sources_text"` // raw pool literal (phone----sms_url per line)
}

// normalized returns a JSON-safe phone-pool state.  A newly installed server
// has no persisted phone pool, so Go's zero values would otherwise become
// null in JSON.  The admin UI expects collection fields to be iterable.
func (s PhonePoolState) normalized() PhonePoolState {
	if s.Entries == nil {
		s.Entries = []PhoneEntry{}
	}
	if s.Used == nil {
		s.Used = map[string]int{}
	}
	if s.Banned == nil {
		s.Banned = map[string]BannedPhone{}
	}
	if s.LastUsed == nil {
		s.LastUsed = map[string]time.Time{}
	}
	if s.PurchasedAt == nil {
		s.PurchasedAt = map[string]time.Time{}
	}
	return s
}

// MarshalJSON keeps the HTTP API and persisted files stable for an empty
// phone pool: collections are encoded as [] / {} rather than null.
func (s PhonePoolState) MarshalJSON() ([]byte, error) {
	type phonePoolState PhonePoolState
	return json.Marshal(phonePoolState(s.normalized()))
}

// UnmarshalJSON also normalizes legacy state files that contain null
// collection fields, so subsequent code can safely use the collections.
func (s *PhonePoolState) UnmarshalJSON(data []byte) error {
	type phonePoolState PhonePoolState
	var decoded phonePoolState
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*s = PhonePoolState(decoded).normalized()
	return nil
}

// PhonePool allocates phone numbers, tracks usage/cooldown/bans, polls SMS
// services for the verification code, and can auto-purchase numbers via an
// sms-activate style API (ported from codex PhoneSMSPool / sms_activate.py).
type PhonePool struct {
	st  *store[PhonePoolState]
	sms *SMSActivateClient
	cfg Config
	// logf emits lifecycle messages (may be nil).
	logf func(string, ...any)
}

// NewPhonePool builds the pool backed by reauthorize_phones.json.
func NewPhonePool(cfg Config, logf func(string, ...any)) *PhonePool {
	return &PhonePool{
		st:   &store[PhonePoolState]{path: dataFilePath("reauthorize_phones.json")},
		sms:  NewSMSActivateClient(cfg, logf),
		cfg:  cfg,
		logf: logf,
	}
}

func (p *PhonePool) log(format string, args ...any) {
	if p.logf != nil {
		p.logf(format, args...)
	}
}

// Snapshot returns a copy of the pool state for the UI.
func (p *PhonePool) Snapshot() PhonePoolState {
	st := p.st.snapshot().normalized()
	hydrateEntryUsage(&st)
	return st
}

// hydrateEntryUsage copies the authoritative used map onto each entry so the
// 手机管理 table (which renders entries[].used) matches live allocations.
func hydrateEntryUsage(st *PhonePoolState) {
	if st == nil {
		return
	}
	for i := range st.Entries {
		phone := st.Entries[i].Phone
		if n, ok := st.Used[phone]; ok {
			st.Entries[i].Used = n
		}
	}
}

// toE164Phone normalizes a pool/API number to the E.164 form OpenAI's
// add-phone/send endpoint expects: a leading '+' and digits only.
// The phone pool stores numbers without '+', but a successful browser
// capture sends {"phone_number":"+1639...","channel":"sms"}.
func toE164Phone(phone string) string {
	s := strings.TrimSpace(phone)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, "(", "")
	s = strings.ReplaceAll(s, ")", "")
	s = strings.ReplaceAll(s, ".", "")
	if strings.HasPrefix(s, "00") {
		s = s[2:]
	}
	s = strings.TrimPrefix(s, "+")
	digits := make([]rune, 0, len(s))
	for _, r := range s {
		if r >= '0' && r <= '9' {
			digits = append(digits, r)
		}
	}
	if len(digits) == 0 {
		return ""
	}
	return "+" + string(digits)
}

// parsePoolText converts the literal pool into entries (电话池：phone----sms_url).
func parsePoolText(text string) []PhoneEntry {
	var out []PhoneEntry
	seen := map[string]bool{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		phone := line
		smsURL := ""
		if idx := strings.Index(line, "----"); idx >= 0 {
			phone = strings.TrimSpace(line[:idx])
			smsURL = strings.TrimSpace(line[idx+4:])
		}
		phone = strings.TrimSpace(strings.TrimPrefix(phone, "+"))
		if phone == "" || seen[phone] {
			continue
		}
		seen[phone] = true
		out = append(out, PhoneEntry{Phone: phone, SMSURL: smsURL})
	}
	return out
}

// ImportText replaces the textual pool (bulk import from the 手机管理 page).
func (p *PhonePool) ImportText(text string) (int, error) {
	entries := parsePoolText(text)
	st, err := p.st.mutate(func(v *PhonePoolState) {
		v.SourcesText = text
		if v.Used == nil {
			v.Used = map[string]int{}
		}
		if v.LastUsed == nil {
			v.LastUsed = map[string]time.Time{}
		}
		for i := range entries {
			if n, ok := v.Used[entries[i].Phone]; ok {
				entries[i].Used = n
			}
		}
		v.Entries = entries
	})
	if err != nil {
		return 0, err
	}
	return len(st.Entries), nil
}

// Allocate picks the next usable phone: not banned, under max usage, past its
// cooldown. If the static pool is exhausted it tries SMS-Activate auto purchase.
func (p *PhonePool) Allocate(ctx context.Context) (PhoneEntry, error) {
	now := time.Now()
	v := p.st.snapshot()
	if v.Used == nil {
		v.Used = map[string]int{}
	}
	if v.Banned == nil {
		v.Banned = map[string]BannedPhone{}
	}
	if v.LastUsed == nil {
		v.LastUsed = map[string]time.Time{}
	}
	if v.PurchasedAt == nil {
		v.PurchasedAt = map[string]time.Time{}
	}

	maxUsage := p.cfg.PhonePoolMaxUsage
	if maxUsage <= 0 {
		maxUsage = 2
	}
	cooldown := time.Duration(p.cfg.PhoneCooldownSec) * time.Second

	for i := range v.Entries {
		e := v.Entries[i]
		if e.Phone == "" {
			continue
		}
		if ban, banned := v.Banned[e.Phone]; banned {
			if ban.UnbanAt != "" {
				if t, err := time.Parse(time.RFC3339, ban.UnbanAt); err == nil && t.After(now) {
					continue
				}
				delete(v.Banned, e.Phone) // lifted lazily
			} else {
				continue
			}
		}
		if v.Used[e.Phone] >= maxUsage {
			continue
		}
		if last, ok := v.LastUsed[e.Phone]; ok && cooldown > 0 && now.Sub(last) < cooldown {
			continue
		}
		// allocate
		v.Used[e.Phone]++
		v.LastUsed[e.Phone] = now
		entry := v.Entries[i]
		entry.Used = v.Used[e.Phone]
		_, err := p.st.mutate(func(s *PhonePoolState) {
			s.Used = v.Used
			s.LastUsed = v.LastUsed
			s.Banned = v.Banned
			for j := range s.Entries {
				if s.Entries[j].Phone == e.Phone {
					s.Entries[j].Used = v.Used[e.Phone]
					break
				}
			}
		})
		if err != nil {
			return PhoneEntry{}, err
		}
		p.log("[手机池] 分配号码 %s (已用 %d/%d)", entry.Phone, entry.Used, maxUsage)
		return entry, nil
	}

	// Static pool has no usable number: try SMS-Activate auto purchase.
	if p.sms != nil {
		if bought, err := p.sms.BuyNumber(ctx); err == nil && bought.Phone != "" {
			bought.Used = 1
			_, _ = p.st.mutate(func(s *PhonePoolState) {
				if s.Used == nil {
					s.Used = map[string]int{}
				}
				s.Used[bought.Phone] = 1
				s.Entries = append(s.Entries, bought)
				if s.LastUsed == nil {
					s.LastUsed = map[string]time.Time{}
				}
				s.LastUsed[bought.Phone] = time.Now()
				if s.PurchasedAt == nil {
					s.PurchasedAt = map[string]time.Time{}
				}
				s.PurchasedAt[bought.Phone] = time.Now()
			})
			p.log("[手机池] 通过 SMS-Activate 自动购买了号码 %s", bought.Phone)
			return bought, nil
		} else if err != nil {
			p.log("[手机池] SMS-Activate 购买号码失败: %v", err)
		}
	}

	return PhoneEntry{}, fmt.Errorf("手机号池为空: 所有号码要么已用满 %d 次上限，要么被禁用 (可在手机管理页面补充号码或开启 SMS-Activate 自动购买)",
		maxUsage)
}

// MarkResult applies the outcome of using a phone. On failure the error is
// classified and the phone may be banned (ported from the codex PhonePool
// callback: voip/blacklisted/used_up -> permanent, phone_rate_limited -> 48h,
// fraud_guard/captcha -> IP-related, no ban).
func (p *PhonePool) MarkResult(phone string, ok bool, errText string) {
	_, _ = p.st.mutate(func(v *PhonePoolState) {
		if !ok {
			if v.Banned == nil {
				v.Banned = map[string]BannedPhone{}
			}
			kind := classifyPhoneError(errText)
			now := time.Now()
			switch kind {
			case "invalid_phone_number":
				v.Banned[phone] = BannedPhone{
					Reason:   "invalid_phone_number (OpenAI 判定号码无效)",
					BannedAt: now.Format(time.RFC3339),
				}
			case "voip", "phone_blacklisted", "phone_used_up":
				v.Banned[phone] = BannedPhone{Reason: "phone_" + kind, BannedAt: now.Format(time.RFC3339)}
			case "phone_rate_limited":
				unbanAt := now.Add(48 * time.Hour)
				v.Banned[phone] = BannedPhone{
					Reason:   "phone_rate_limited (OpenAI 对号码 48h 限流)",
					BannedAt: now.Format(time.RFC3339),
					UnbanAt:  unbanAt.Format(time.RFC3339),
				}
			case "fraud_guard", "captcha":
				// IP-related; the number itself is fine, do not ban it.
			}
		}
	})
}

// BanPhone permanently bans a specific phone.
func (p *PhonePool) BanPhone(phone string, reason string) error {
	_, err := p.st.mutate(func(v *PhonePoolState) {
		if v.Banned == nil {
			v.Banned = map[string]BannedPhone{}
		}
		v.Banned[phone] = BannedPhone{Reason: reason, BannedAt: time.Now().Format(time.RFC3339)}
	})
	return err
}

// UnbanPhone removes phones from the banned set.
func (p *PhonePool) UnbanPhone(phones []string) (int, error) {
	st, err := p.st.mutate(func(v *PhonePoolState) {
		for _, phone := range phones {
			delete(v.Banned, phone)
		}
	})
	if err != nil {
		return 0, err
	}
	return len(st.Banned), nil
}

// ClearBanned wipes all bans.
func (p *PhonePool) ClearBanned() (int, error) {
	st, err := p.st.mutate(func(v *PhonePoolState) {
		v.Banned = map[string]BannedPhone{}
	})
	if err != nil {
		return 0, err
	}
	return len(st.Banned), nil
}

// ClearAll removes every number and its associated usage, ban, and purchase
// metadata from the pool.
func (p *PhonePool) ClearAll() (int, error) {
	cleared := 0
	_, err := p.st.mutate(func(v *PhonePoolState) {
		cleared = len(v.Entries)
		v.Entries = []PhoneEntry{}
		v.Used = map[string]int{}
		v.Banned = map[string]BannedPhone{}
		v.LastUsed = map[string]time.Time{}
		v.PurchasedAt = map[string]time.Time{}
		v.SourcesText = ""
	})
	if err != nil {
		return 0, err
	}
	return cleared, nil
}

// ResetUsage resets usage counters (optionally for a subset of phones).
func (p *PhonePool) ResetUsage(phones []string) (int, error) {
	st, err := p.st.mutate(func(v *PhonePoolState) {
		if v.Used == nil {
			v.Used = map[string]int{}
		}
		if len(phones) == 0 {
			v.Used = map[string]int{}
		} else {
			for _, phone := range phones {
				delete(v.Used, phone)
			}
		}
		for i := range v.Entries {
			if len(phones) == 0 {
				v.Entries[i].Used = 0
				continue
			}
			for _, phone := range phones {
				if v.Entries[i].Phone == phone {
					v.Entries[i].Used = 0
					break
				}
			}
		}
	})
	if err != nil {
		return 0, err
	}
	return len(st.Used), nil
}

// ---------------------------------------------------------------------------
// SMS polling & verification-code extraction (ported from the codex flow)
// ---------------------------------------------------------------------------

// classifyPhoneError mirrors the codex _classify_phone_send_error.
func classifyPhoneError(text string) string {
	t := strings.ToLower(text)
	if strings.Contains(t, "rate_limit_exceeded") &&
		(strings.Contains(t, "phone verification") || strings.Contains(t, "phone_verification") ||
			strings.Contains(t, "made too many") || strings.Contains(t, "add-phone")) {
		return "phone_rate_limited"
	}
	if strings.Contains(t, "fraud_guard") || strings.Contains(t, "suspicious behavior from phone numbers") {
		return "fraud_guard"
	}
	if strings.Contains(t, "voip_phone_disallowed") {
		return "voip"
	}
	if strings.Contains(t, "invalid_phone_number") || strings.Contains(t, "invalid phone number") {
		return "invalid_phone_number"
	}
	if strings.Contains(t, "phone_blacklisted") || strings.Contains(t, "phone_blocked") {
		return "phone_blacklisted"
	}
	if strings.Contains(t, "phone_already_used") || strings.Contains(t, "phone_max_usage_exceeded") {
		return "phone_used_up"
	}
	if strings.Contains(t, "rate_limit") || strings.Contains(t, "too_many_requests") || strings.Contains(t, " 429") || strings.Contains(t, "\"429") {
		return "rate_limit"
	}
	if strings.Contains(t, "captcha") || strings.Contains(t, "challenge") || strings.Contains(t, "cloudflare") {
		return "captcha"
	}
	return "unknown"
}

var (
	smsJSONFields = []string{"code", "content", "msg", "message", "sms", "sms_content", "smsContent", "text", "body", "data"}
	smsTimeFields = []string{"code_time", "codeTime", "sms_time", "smsTime", "received_at", "receivedAt", "receive_time", "receiveTime", "create_time", "createTime", "created_at", "createdAt", "time", "timestamp", "ts", "date"}
	smsKeywordRe  = regexp.MustCompile(`(?i)OpenAI|ChatGPT|验证代码|验证码|verification\s*code`)
	code6Re       = regexp.MustCompile(`[0-9]+`)
	codeKeywordRe = regexp.MustCompile(`(?i)(?:OpenAI|ChatGPT|验证代码|验证码|verification\s*code)[^0-9]{0,40}?([0-9]{6})`)
)

// parseSmsTimestamp converts a JSON value into epoch seconds.
func parseSmsTimestamp(v any) float64 {
	switch val := v.(type) {
	case float64:
		if val > 1e12 {
			val /= 1000.0
		}
		return val
	case int:
		f := float64(val)
		if f > 1e12 {
			f /= 1000.0
		}
		return f
	case string:
		s := strings.TrimSpace(val)
		if allDigits(s) {
			f, _ := strconv.ParseFloat(s, 64)
			if f > 1e12 {
				f /= 1000.0
			}
			return f
		}
		for _, layout := range []string{"2006-01-02 15:04:05", "2006/01/02 15:04:05", "2006-01-02T15:04:05", "2006-01-02T15:04:05Z", "2006-01-02 15:04", "2006/01/02 15:04"} {
			if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
				return float64(t.Unix())
			}
		}
	}
	return 0
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

type smsCandidate struct {
	content string
	ts      float64
}

func containsFold(list []string, v string) bool {
	l := strings.ToLower(v)
	for _, item := range list {
		if strings.ToLower(item) == l {
			return true
		}
	}
	return false
}

// collectSmsCandidates walks a decoded JSON object gathering (content, ts)
// pairs from known SMS content/time fields (recursive, codex-style).
func collectSmsCandidates(obj any, inheritedTS float64, out *[]smsCandidate) {
	if obj == nil {
		return
	}
	switch node := obj.(type) {
	case map[string]any:
		localTS := inheritedTS
		for _, tk := range smsTimeFields {
			if v, ok := node[tk]; ok {
				if ts := parseSmsTimestamp(v); ts > 0 {
					localTS = ts
					break
				}
			}
		}
		for k, v := range node {
			if s, ok := v.(string); ok {
				if containsFold(smsJSONFields, k) {
					*out = append(*out, smsCandidate{content: s, ts: localTS})
				}
			} else {
				collectSmsCandidates(v, localTS, out)
			}
		}
	case []any:
		for _, item := range node {
			collectSmsCandidates(item, inheritedTS, out)
		}
	}
}

func pick6(s string) string {
	for _, m := range code6Re.FindAllString(s, -1) {
		if len(m) == 6 {
			return m
		}
	}
	return ""
}

// ExtractSMSCode extracts a 6-digit code from an SMS API response, honouring the
// startTime window so stale codes are ignored (codex _extract_sms_code port).
func ExtractSMSCode(text string, startTime float64) string {
	s := strings.TrimSpace(text)
	if s == "" {
		return ""
	}
	// 1) JSON-aware extraction.
	if strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[") {
		var parsed any
		if err := json.Unmarshal([]byte(s), &parsed); err == nil {
			var cands []smsCandidate
			collectSmsCandidates(parsed, 0, &cands)
			if len(cands) > 0 {
				grace := 30.0
				pool := cands[:0]
				for _, c := range cands {
					if startTime == 0 || c.ts == 0 || c.ts+grace >= startTime {
						pool = append(pool, c)
					}
				}
				// prefer entries mentioning OpenAI, then shorter text.
				bestIdx := -1
				for i := range pool {
					if bestIdx < 0 {
						bestIdx = i
						continue
					}
					curKeyword := smsKeywordRe.MatchString(pool[i].content)
					bestKeyword := smsKeywordRe.MatchString(pool[bestIdx].content)
					if curKeyword != bestKeyword {
						if curKeyword {
							bestIdx = i
						}
						continue
					}
					if len(pool[i].content) < len(pool[bestIdx].content) {
						bestIdx = i
					}
				}
				if bestIdx >= 0 {
					if code := pick6(pool[bestIdx].content); code != "" {
						return code
					}
				}
				if startTime != 0 {
					return "" // JSON non-empty but all stale -> do not fall back to regex.
				}
			}
		}
	}
	// 2) keyword-near text.
	if m := codeKeywordRe.FindStringSubmatch(s); len(m) > 1 {
		return m[1]
	}
	// 3) any 6-digit fallback.
	return pick6(s)
}

// PollSMSCode polls smsURL until an OpenAI-style code appears or timeout elapses.
func (p *PhonePool) PollSMSCode(ctx context.Context, smsURL string, startTime time.Time, timeout time.Duration) (string, error) {
	client := &http.Client{Timeout: 15 * time.Second}
	deadline := time.Now().Add(timeout)
	logEvery := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, smsURL, nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
		resp, err := client.Do(req)
		if err == nil {
			var raw []byte
			if resp.StatusCode == 200 {
				raw, _ = io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			}
			resp.Body.Close()
			if resp.StatusCode == 200 {
				text := string(raw)
				if code := ExtractSMSCode(text, float64(startTime.Unix())); code != "" {
					return code, nil
				}
				if time.Now().After(logEvery) {
					trunc := text
					if len(trunc) > 160 {
						trunc = trunc[:160]
					}
					p.log("[手机池] 未在 SMS 响应中找到验证码, 预览: %s", trunc)
					logEvery = time.Now().Add(10 * time.Second)
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
	return "", fmt.Errorf("等待短信验证码超时 (%ds)", int(timeout.Seconds()))
}
