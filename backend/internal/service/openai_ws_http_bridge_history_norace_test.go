//go:build unit && !race

package service

import "time"

const largeBridgeFrameTestTimeout = 30 * time.Second
const largeFirstMessageReadTimeout = 10 * time.Second
