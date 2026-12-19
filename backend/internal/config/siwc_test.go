package config

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSIWCConfigRequiresLoopbackAndDurableKey(t *testing.T) {
	cfg := &Config{}
	require.NoError(t, cfg.validateSIWC())
	cfg.SIWC.OwnerUserID = 42
	cfg.Server.Host = "0.0.0.0"
	require.ErrorContains(t, cfg.validateSIWC(), "loopback")
	cfg.Server.Host = "127.0.0.1"
	require.ErrorContains(t, cfg.validateSIWC(), "persistent")
	cfg.Totp.EncryptionKeyConfigured = true
	require.NoError(t, cfg.validateSIWC())
}
