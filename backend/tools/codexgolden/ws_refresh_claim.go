//go:build linux

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

// The pinned CLI races its regular turn against an empty startup prewarm.
// Synchronize the local server's final upgrade with the CLI's actual atomic
// claim. Never hold the 401s or the token response, or change any WS frames.
const wsClaimLogFilter = "codex_core::session::startup_prewarm=debug"
const wsClaimMessage = "regular turn claimed the startup prewarm"

var wsClaimLine = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{6}Z DEBUG startup_prewarm\.resolve: codex_core::session::startup_prewarm: ` + wsClaimMessage + ` state="before_warmup"$`)

type wsClaimEvidence struct {
	State      string `json:"state"`
	LineSHA256 string `json:"line_sha256"`
	Observed   int64  `json:"observed_at_unix_nano"`
	Released   int64  `json:"release_at_unix_nano"`
	RequestSeq int    `json:"request_seq"`
	Conn       int    `json:"conn"`
}

// One instance per driver process. Only os/exec's stderr copier writes lines.
// The fake upstream reads the claim concurrently, before writing its 101.
type wsRefreshClaim struct {
	mu      sync.Mutex
	ready   chan struct{}
	pending []byte
	proof   wsClaimEvidence
	err     error
}

func newWSRefreshClaim(sc scenario) *wsRefreshClaim {
	if os.Getenv("CODEXGOLDEN_SOURCE_BUILD_RECEIPT") == "" || sc.Name != "ws_unauthorized_refresh" || !sc.NativeState || !sc.UnauthorizedUntilRefresh || sc.RejectWebSocket {
		return nil
	}
	return &wsRefreshClaim{ready: make(chan struct{})}
}

// fail is called with mu held. A failed observation cannot be retried.
func (g *wsRefreshClaim) fail(err error) error {
	if g.err == nil {
		g.err = err
		if g.proof.Observed == 0 {
			close(g.ready)
		}
	}
	return g.err
}

// Keep copying the original stderr even after rejecting an invalid signal.
func (g *wsRefreshClaim) Write(p []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := len(p)
	for len(p) > 0 && g.err == nil {
		line, rest, complete := bytes.Cut(p, []byte{'\n'})
		if len(g.pending)+len(line) > 1<<20 {
			g.fail(errors.New("WS refresh CLI log line too long"))
			break
		}
		g.pending = append(g.pending, line...)
		if !complete {
			break
		}
		if bytes.Contains(g.pending, []byte("codex_core::session::startup_prewarm: startup websocket prewarm ")) {
			g.fail(errors.New("CLI reported startup prewarm failure or timeout during WS refresh"))
			break
		}
		if bytes.Contains(g.pending, []byte(wsClaimMessage)) {
			if g.proof.Observed != 0 || !wsClaimLine.Match(g.pending) {
				g.fail(errors.New("unexpected or duplicate WS refresh startup claim"))
				break
			}
			g.proof = wsClaimEvidence{State: "before_warmup", Observed: time.Now().UnixNano(), LineSHA256: fmt.Sprintf("%x", sha256.Sum256(g.pending))}
			close(g.ready)
		}
		g.pending = g.pending[:0]
		p = rest
	}
	return n, nil
}

func (g *wsRefreshClaim) beforeUpgrade(seq, conn int, limit time.Duration) error {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-g.ready:
	case <-timer.C:
		g.mu.Lock()
		defer g.mu.Unlock()
		return g.fail(errors.New("timed out waiting for WS refresh startup claim"))
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err != nil {
		return g.err
	}
	if g.proof.Released != 0 || seq <= 0 || conn <= 0 {
		return g.fail(errors.New("invalid or repeated WS refresh upgrade"))
	}
	g.proof.RequestSeq = seq
	g.proof.Conn = conn
	g.proof.Released = time.Now().UnixNano()
	return nil
}

func (g *wsRefreshClaim) save(root string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err != nil {
		return g.err
	}
	if g.proof.Observed == 0 || g.proof.Released < g.proof.Observed || bytes.Contains(g.pending, []byte(wsClaimMessage)) {
		return errors.New("missing or incomplete WS refresh startup claim or upgrade")
	}
	data, err := json.Marshal(g.proof)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(root, "ws-refresh-claim.json"), data, 0600)
}
