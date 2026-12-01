package reauthorize

import (
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/pquerna/otp/totp"
)

var totpSecretRegex = regexp.MustCompile(`^[A-Z2-7]{16,128}$`)

// NormalizeTotpSecret trims, uppercases and strips whitespace / padding from a
// Base32 TOTP secret before validating it.
func NormalizeTotpSecret(value string) (string, error) {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(value)) {
		if r == '=' || unicode.IsSpace(r) {
			continue
		}
		b.WriteRune(r)
	}
	normalized := b.String()
	if normalized == "" {
		return "", fmt.Errorf("2FA 密钥不能为空")
	}
	if !totpSecretRegex.MatchString(normalized) {
		return "", fmt.Errorf("2FA 密钥格式错误，只能包含 Base32（基础三十二进制）的 A-Z 和 2-7")
	}
	return normalized, nil
}

// GenerateTotpCode creates the current 6-digit TOTP code for a normalized or
// raw Base32 secret.
func GenerateTotpCode(secret string, now time.Time) (string, error) {
	normalized, err := NormalizeTotpSecret(secret)
	if err != nil {
		return "", err
	}
	return totp.GenerateCode(normalized, now)
}
