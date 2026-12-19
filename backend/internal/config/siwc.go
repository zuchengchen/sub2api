package config

import (
	"fmt"
	"net"
)

type SIWCConfig struct {
	// OwnerUserID is the only browser-authenticated administrator who can use SIWC.
	// Zero disables the feature.
	OwnerUserID int64 `mapstructure:"owner_user_id"`
}

func (c *Config) validateSIWC() error {
	if c.SIWC.OwnerUserID < 0 {
		return fmt.Errorf("siwc.owner_user_id must be nonnegative")
	}
	if c.SIWC.OwnerUserID == 0 {
		return nil
	}
	if ip := net.ParseIP(c.Server.Host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("SIWC requires a loopback server.host")
	}
	if !c.Totp.EncryptionKeyConfigured {
		return fmt.Errorf("SIWC requires a persistent totp.encryption_key")
	}
	return nil
}
