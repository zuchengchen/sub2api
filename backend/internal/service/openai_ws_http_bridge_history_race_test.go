//go:build unit && race

package service

import "time"

// The race detector instruments repeated scans of the 40 MiB replay payload.
const largeBridgeFrameTestTimeout = 180 * time.Second

// The 16 MiB first-frame test also scans the payload under race instrumentation.
const largeFirstMessageReadTimeout = 60 * time.Second
