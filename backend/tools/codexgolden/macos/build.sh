#!/bin/bash
# Explicit list selects the shared synthetic fixture without building the Linux gateway.
set -euo pipefail
cd "$(dirname "$0")/.."
go test -mod=readonly -c -o "$1" \
  main.go clienthello.go code_mode_tool.go compare.go evidence.go fakeupstream.go \
  gateway_fingerprint_evidence.go h2_capture.go h2_frame_trace.go native_continuation.go \
  normalize.go record_normalize.go source_build.go statsig_bootstrap.go trace.go ws_capture.go ws_integrity.go \
  ws_refresh.go ws_refresh_claim.go mac_record_test.go
