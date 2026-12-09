package reauthorize

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeTotpSecret(t *testing.T) {
	secret, err := NormalizeTotpSecret("  jbsw y3dp ehpk3pxp==  ")
	require.NoError(t, err)
	assert.Equal(t, "JBSWY3DPEHPK3PXP", secret)
}

func TestParsePickupInfo2FARoundTrip(t *testing.T) {
	info := ParsePickupInfo(GroupPasswordTOTP, "user@example.com----secret-pass----jbsw y3dp ehpk3pxp==")
	assert.Equal(t, "user@example.com", info.Email)
	assert.Equal(t, "secret-pass", info.Password)
	assert.Equal(t, "JBSWY3DPEHPK3PXP", info.TotpSecret)
	assert.Equal(t, "user@example.com----secret-pass----JBSWY3DPEHPK3PXP", info.String(GroupPasswordTOTP))
}

func TestGenerateTotpCodeRFC6238(t *testing.T) {
	code, err := GenerateTotpCode("GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ", time.Unix(59, 0).UTC())
	require.NoError(t, err)
	assert.Equal(t, "287082", code)
}

func TestGenerateTotpCodeMicrosoft31CharSecret(t *testing.T) {
	code, err := GenerateTotpCode("EKB4WSD2NOLESLL77CARTEYXANDAN2Z", time.Unix(1_700_000_000, 0).UTC())
	require.NoError(t, err)
	assert.Regexp(t, `^\d{6}$`, code)
}
