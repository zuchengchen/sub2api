//go:build unit

package service

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIssue594ReviewBPSCannotAdvertiseBrokenBridges(t *testing.T) {
	caps := connectionCapabilities("bps", "openid offline_access")
	require.NotContains(t, caps, "chat_completions", "BPS may only advertise bridges that its real forwarding paths implement")
}
