package reauthorize

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDefaultConfigDefaultsToEmailOTP ensures new installs / fresh config files
// prefer 直接邮箱验证码 (passwordless) when the auth server answers the email
// step with the password page.
func TestDefaultConfigDefaultsToEmailOTP(t *testing.T) {
	cfg := DefaultConfig()
	assert.Equal(t, "email_otp", cfg.OAuthPasswordLoginMode)
	assert.Equal(t, DefaultAutoReauthConcurrency, cfg.AutoReauthConcurrency)
}

// TestPasswordLoginModeNormalization covers legacy / handwritten JSON values.
func TestPasswordLoginModeNormalization(t *testing.T) {
	assert.Equal(t, "email_otp", passwordLoginMode(Config{}))
	assert.Equal(t, "email_otp", passwordLoginMode(Config{OAuthPasswordLoginMode: "email"}))
	assert.Equal(t, "email_otp", passwordLoginMode(Config{OAuthPasswordLoginMode: "passwordless"}))
	assert.Equal(t, "email_otp", passwordLoginMode(Config{OAuthPasswordLoginMode: "email_otp"}))
	assert.Equal(t, "password", passwordLoginMode(Config{OAuthPasswordLoginMode: "password"}))
}

// TestConfigJSONRoundTripsPasswordLoginMode ensures the mode survives a JSON
// persist/load cycle (as done by the store).
func TestConfigJSONRoundTripsPasswordLoginMode(t *testing.T) {
	payload, err := json.Marshal(Config{OAuthPasswordLoginMode: "email_otp"})
	require.NoError(t, err)

	var decoded Config
	require.NoError(t, json.Unmarshal(payload, &decoded))
	assert.Equal(t, "email_otp", decoded.OAuthPasswordLoginMode)
}

// TestConfigJSONOmitsLegacyFieldWithoutBreakingDecode ensures config files
// written before this field existed still decode (default applied at read time).
func TestConfigJSONOmitsLegacyFieldWithoutBreakingDecode(t *testing.T) {
	var decoded Config
	require.NoError(t, json.Unmarshal([]byte(`{"otp_timeout_sec": 120}`), &decoded))
	assert.Equal(t, "", decoded.OAuthPasswordLoginMode)
	// passwordLoginMode resolves the missing value to the desired default.
	assert.Equal(t, "email_otp", passwordLoginMode(decoded))
}
