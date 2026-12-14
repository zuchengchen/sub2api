//go:build unit && race

package service

import "time"

// The race detector instruments repeated scans of the 40 MiB replay payload.
const largeBridgeFrameTestTimeout = 180 * time.Second
