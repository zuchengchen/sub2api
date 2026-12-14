//go:build unit && !race

package service

import "time"

const largeBridgeFrameTestTimeout = 30 * time.Second
