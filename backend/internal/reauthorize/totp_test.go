package reauthorize

import (
	"testing"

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
