package reauthorize

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// OpenAI Sentinel (v2) token builder — ported from codex sentinel_service.py
// (_SDK fingerprint_config / requirements_token / enforcement_token / PoW).
// ---------------------------------------------------------------------------

const (
	sentinelReqURL   = "https://sentinel.openai.com/backend-api/sentinel/req"
	sentinelFrameURL = "https://sentinel.openai.com/backend-api/sentinel/frame.html"
	sentinelSDKURL   = "https://sentinel.openai.com/sentinel/20260219f9f6/sdk.js"
)

// sentinelSession is the persona shared between auth.openai.com and
// sentinel.openai.com for one authorization run.
type sentinelSession struct {
	DeviceID  string
	UserAgent string
}

// mixedFNV implements the PoW hash (FNV-1a 32 + finalizer) used by
// enforcement-token proof-of-work.
func mixedFNV(text string) string {
	e := uint32(2166136261)
	for i := 0; i < len(text); i++ {
		e ^= uint32(text[i])
		e *= 16777619
	}
	e ^= e >> 16
	e *= 2246822507
	e ^= e >> 13
	e *= 3266489909
	e ^= e >> 16
	return fmt.Sprintf("%08x", e)
}

func randomHex(n int) string {
	raw := make([]byte, (n+1)/2)
	if _, err := rand.Read(raw); err != nil {
		// fall back to a timestamp-derived hex (defensive only)
		return fmt.Sprintf("%032x", time.Now().UnixNano())[:n]
	}
	return fmt.Sprintf("%x", raw)[:n]
}

func randomInt(min, max int) int {
	if max <= min {
		return min
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(max-min+1)))
	if err != nil {
		return min
	}
	return min + int(n.Int64())
}

// browserEntropy mirrors codex _browser_entropy: a pseudo-random 0.10000..0.99999
func browserEntropy() float64 {
	return float64(randomInt(10000, 99999)) / 100000.0
}

func randomChoice(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[randomInt(0, len(values)-1)]
}

func mustB64JSON(v any) string {
	raw, _ := json.Marshal(v)
	return base64.StdEncoding.EncodeToString(raw)
}

// sentinelSDK is the in-page SDK mimic (codex _SDK). One instance must be
// reused for both fetch_sentinel_challenge and token building so the server's
// dx encryption key matches our token profile.
type sentinelSDK struct {
	sessionID           string
	timeOrigin          float64
	entropyA            float64
	entropyB            float64
	windowFlags         []int
	screenWidth         int
	screenHeight        int
	heapLimit           int64
	hardwareConcurrency int
	language            string
	languagesJoin       string
	platform            string
	vendor              string
	tzOffset            int
	deviceID            string
	userAgent           string
	scriptURL           string
	navProbe            string
	docProbe            string
	winProbe            string
	perfStart           time.Time
}

func newSentinelSDK(s *sentinelSession) *sentinelSDK {
	flagsPool := [][]int{
		{0, 0, 0, 0, 0, 0, 0},
		{1, 0, 0, 0, 0, 0, 0},
		{0, 1, 0, 0, 0, 0, 0},
	}
	sdk := &sentinelSDK{
		screenWidth:         1920,
		screenHeight:        1080,
		heapLimit:           4294967296,
		hardwareConcurrency: 8,
		language:            "en-US",
		languagesJoin:       "en-US,en",
		platform:            "Win32",
		vendor:              "Google Inc.",
		tzOffset:            0,
		sessionID:           randomHex(32),
		timeOrigin:          float64(int(time.Now().UnixMilli()) - randomInt(5000, 120000)),
		entropyA:            browserEntropy(),
		entropyB:            browserEntropy(),
		scriptURL:           sentinelSDKURL,
		windowFlags:         append([]int(nil), flagsPool[randomInt(0, len(flagsPool)-1)]...),
		perfStart:           time.Now(),
	}
	navP, docP, winP := sentinelProbeDefaults(sdk.language)
	sdk.navProbe = navP
	sdk.docProbe = docP
	sdk.winProbe = winP
	if s != nil {
		sdk.deviceID = s.DeviceID
		sdk.userAgent = s.UserAgent
	}
	return sdk
}

func sentinelProbeDefaults(language string) (string, string, string) {
	if strings.HasPrefix(strings.ToLower(language), "zh") {
		return "clipboard\u2212[object Clipboard]", "__reactContainer$b63yiita51i", "releaseEvents"
	}
	return "xr\u2212[object XRSystem]", "location", "ondblclick"
}

func localizedTZ(offsetMin int, language string) string {
	lang := strings.ToLower(strings.TrimSpace(language))
	switch offsetMin {
	case 420:
		if strings.HasPrefix(lang, "zh") {
			return "北美山区标准时间"
		}
		return "Mountain Standard Time"
	case 480:
		if strings.HasPrefix(lang, "zh") {
			return "太平洋标准时间"
		}
		return "Pacific Standard Time"
	case 0:
		if strings.HasPrefix(lang, "zh") {
			return "协调世界时"
		}
		return "Coordinated Universal Time"
	}
	return ""
}

func (sdk *sentinelSDK) dateString() string {
	offsetMin := sdk.tzOffset
	sign := "+"
	if offsetMin < 0 {
		sign = "-"
		offsetMin = -offsetMin
	}
	hours := offsetMin / 60
	mins := offsetMin % 60
	zoneSeconds := (hours*60 + mins) * 60
	if sign == "-" {
		zoneSeconds = -zoneSeconds
	}
	localNow := time.Now().UTC().Add(time.Duration(zoneSeconds) * time.Second)
	ts := localNow.Format("Mon Jan 02 2006 15:04:05")
	label := localizedTZ(sdk.tzOffset, sdk.language)
	if label == "" {
		return fmt.Sprintf("%s GMT%s%02d%02d", ts, sign, hours, mins)
	}
	return fmt.Sprintf("%s GMT%s%02d%02d (%s)", ts, sign, hours, mins, label)
}

func (sdk *sentinelSDK) navigatorProbe() string {
	if sdk.navProbe != "" {
		return sdk.navProbe
	}
	sep := "\u2212"
	var probes []string
	probes = append(probes,
		fmt.Sprintf("hardwareConcurrency%s%d", sep, maxInt(1, sdk.hardwareConcurrency)),
		fmt.Sprintf("language%s%s", sep, strings.TrimSpace(sdk.language)),
		fmt.Sprintf("languages%s%s", sep, strings.TrimSpace(sdk.languagesJoin)),
		fmt.Sprintf("platform%s%s", sep, strings.TrimSpace(sdk.platform)),
	)
	if strings.TrimSpace(sdk.vendor) != "" {
		probes = append(probes, fmt.Sprintf("vendor%s%s", sep, strings.TrimSpace(sdk.vendor)))
	}
	return probes[0]
}

func (sdk *sentinelSDK) documentProbe() string {
	if sdk.docProbe != "" {
		return sdk.docProbe
	}
	suffix := strings.ToLower(strings.TrimSpace(sdk.sessionID))
	if suffix == "" {
		suffix = randomHex(11)
	}
	if len(suffix) > 11 {
		suffix = suffix[:11]
	}
	return randomChoice([]string{
		fmt.Sprintf("__reactContainer$%s", suffix),
		"onvisibilitychange", "hidden", "readyState", "characterSet",
	})
}

func (sdk *sentinelSDK) windowProbe() string {
	if sdk.winProbe != "" {
		return sdk.winProbe
	}
	return randomChoice([]string{"__oai_so_bm", "ondragend", "onbeforematch", "__next_f", "__oai_cached_session"})
}

func (sdk *sentinelSDK) perfNow() float64 {
	return float64(time.Since(sdk.perfStart).Microseconds()) / 1000.0
}

func (sdk *sentinelSDK) reqElapsed() float64 {
	return float64(time.Since(sdk.perfStart).Microseconds()) / 1000.0
}

// fingerprintConfig builds the 25-field profile list (codex fingerprint_config).
func (sdk *sentinelSDK) fingerprintConfig(forPow bool, nonce, elapsed int) []any {
	var f3, f9 any
	if forPow {
		f3 = nonce
		f9 = elapsed
	} else {
		f3 = sdk.entropyA
		f9 = sdk.entropyB
	}
	cfg := []any{
		sdk.screenWidth + sdk.screenHeight, // [0]
		sdk.dateString(),                   // [1]
		sdk.heapLimit,                      // [2]
		f3,                                 // [3]
		sdk.userAgent,                      // [4]
		sdk.scriptURL,                      // [5]
		nil,                                // [6]
		sdk.language,                       // [7]
		sdk.languagesJoin,                  // [8]
		f9,                                 // [9]
		sdk.navigatorProbe(),               // [10]
		sdk.documentProbe(),                // [11]
		sdk.windowProbe(),                  // [12]
		sdk.perfNow(),                      // [13]
		sdk.sessionID,                      // [14]
		"",                                 // [15]
		sdk.hardwareConcurrency,            // [16]
		sdk.timeOrigin,                     // [17]
		sdk.windowFlags[0],                 // [18]
		sdk.windowFlags[1],                 // [19]
		sdk.windowFlags[2],                 // [20]
		sdk.windowFlags[3],                 // [21]
		sdk.windowFlags[4],                 // [22]
		sdk.windowFlags[5],                 // [23]
		sdk.windowFlags[6],                 // [24]
	}
	return cfg
}

// requirementsToken returns the "gAAAAAC...~S" challenge request token.
func (sdk *sentinelSDK) requirementsToken() string {
	cfg := sdk.fingerprintConfig(false, 1, 0)
	cfg[3] = 1
	cfg[9] = sdk.reqElapsed()
	return "gAAAAAC" + mustB64JSON(cfg) + "~S"
}

// enforcementToken returns the "gAAAAAB...~S" proof; solving PoW when required.
func (sdk *sentinelSDK) enforcementToken(required bool, seed, difficulty string) string {
	if required {
		answer, _ := sdk.solve(seed, difficulty)
		return "gAAAAAB" + answer
	}
	return "gAAAAAB" + mustB64JSON(sdk.fingerprintConfig(false, 0, 0)) + "~S"
}

// solve performs the enforcement proof-of-work (codex _solve, 500k nonce cap).
func (sdk *sentinelSDK) solve(seed, difficulty string) (string, bool) {
	if difficulty == "" {
		difficulty = "0"
	}
	cfg := sdk.fingerprintConfig(true, 0, 0)
	start := time.Now()
	for nonce := 0; nonce < 500000; nonce++ {
		cfg[3] = nonce
		cfg[9] = int(time.Since(start).Milliseconds())
		answer := mustB64JSON(cfg)
		prefix := mixedFNV(seed + answer)
		if len(prefix) > len(difficulty) {
			prefix = prefix[:len(difficulty)]
		}
		if strings.Compare(prefix, difficulty) <= 0 {
			return answer + "~S", true
		}
	}
	return "wQ8Lk5FbGpA2NcR9dShT6gYjU7VxZ4Dtimeout", false
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
