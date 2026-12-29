package codextransport

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Rollout is opt-in. The operator replaces this file atomically. It contains
// only a mode and a list of account IDs, never credentials or user identities.
const RolloutEnv = "SUB2API_CODEX_RUST_ROLLOUT_FILE"

type policy struct {
	Mode     string  `json:"mode"`
	Accounts []int64 `json:"accounts,omitempty"`
	selected map[int64]bool
}

var disabled = &policy{Mode: "off"}
var invalid = &policy{Mode: "invalid"}

type cachedPolicy struct {
	path    string
	expires time.Time
	policy  *policy
}

var cache atomic.Pointer[cachedPolicy]

func readPolicy(path string) *policy {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return invalid
	}
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0022 != 0 || st.Size() > 64<<10 {
		return invalid
	}
	f, err := os.Open(path)
	if err != nil {
		return invalid
	}
	defer f.Close()
	st2, err := f.Stat()
	if err != nil || !os.SameFile(st, st2) {
		return invalid
	}
	raw, err := io.ReadAll(io.LimitReader(f, 65537))
	var p policy
	if err != nil || len(raw) > 65536 || !decodeObject(raw, &p) {
		return invalid
	}
	switch p.Mode {
	case "off", "all":
		if len(p.Accounts) != 0 {
			return invalid
		}
	case "selected":
		if len(p.Accounts) == 0 {
			return invalid
		}
		p.selected = make(map[int64]bool, len(p.Accounts))
		for _, id := range p.Accounts {
			if id <= 0 || p.selected[id] {
				return invalid
			}
			p.selected[id] = true
		}
	default:
		return invalid
	}
	return &p
}

func current() *policy {
	path := os.Getenv(RolloutEnv)
	if path == "" {
		return disabled
	}
	now := time.Now()
	if prev := cache.Load(); prev != nil && prev.path == path && now.Before(prev.expires) {
		return prev.policy
	}
	next := readPolicy(path)
	cache.Store(&cachedPolicy{path, now.Add(time.Second), next})
	return next
}

// Enabled describes account targeting, independent of the service's health.
// A broken control file must not silently convert active Rust traffic to Go.
func Enabled(id int64) bool {
	p := current()
	return p.Mode == "all" || p.Mode == "invalid" || p.selected[id]
}

type sessionPin struct {
	rust    bool
	release bool // frozen even when a proven unsent first attempt moves to Go
	started bool
	last    time.Time
	claimed bool
}

type routeKey [32]byte

const maxPins = 65536
const pinIdle = 24 * time.Hour

var routes = struct {
	sync.Mutex
	pinned map[routeKey]*sessionPin
	sweep  time.Time
}{pinned: make(map[routeKey]*sessionPin)}

// Decision fixes transport before any network attempt. Only the unique first
// owner can move a new pin to Go, and only with proof of no upstream write.
type Decision struct {
	Rust        bool
	key         routeKey
	pin         *sessionPin
	store       *sessionStore
	claim       string
	first       bool
	independent bool
	routeErr    error
}

// Keep the route closed to Go even for callers that only inspect Rust.
func failedDecision(code string) Decision {
	return Decision{Rust: true, routeErr: &transportError{code: code}}
}

// Target looks up pool compatibility without claiming the first send.
func Target(account int64, h http.Header) bool {
	return decide(account, h, false, lookup).Rust
}

// LookupTarget rejects an unavailable route before selecting a pooled socket.
// Target alone cannot distinguish an invalid decision from a Rust pin.
func LookupTarget(account int64, h http.Header) (bool, error) {
	d := decide(account, h, false, lookup)
	return d.Rust, d.Check()
}

// ConfirmRustReuse runs after the socket is acquired and health-checked.
// A concurrent unsent fallback must either win before this claim (no handoff)
// or lose its right to move the session. There is no new dial to claim it.
func ConfirmRustReuse(account int64, h http.Header) error {
	d := Plan(account, h, false)
	if err := d.Check(); err != nil {
		return err
	}
	if !d.Rust {
		return &transportError{code: "session route changed before websocket reuse"}
	}
	return nil
}

func Plan(account int64, h http.Header, independent bool) Decision {
	return decide(account, h, independent, sendAttempt)
}

type routeOperation uint8

const (
	lookup routeOperation = iota
	reserve
	sendAttempt
	legacy
)

// ReleaseProfile freezes the selected protocol while building the initial
// request. Only an actual send can consume the first-attempt fallback right.
func ReleaseProfile(account int64, session string) bool {
	d := decide(account, http.Header{"Session-Id": {session}}, false, reserve)
	if d.pin != nil {
		return d.pin.release
	}
	return d.Rust
}

func sessionKey(path string, account int64, session string) routeKey {
	return sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s", path, account, session)))
}

// ReserveProfile freezes the wire contract before request construction, without
// consuming the first delivery right. A confirmed legacy binding is only a
// default for a missing route. Existing Rust and fallback pins win.
func ReserveProfile(account int64, scoped string, legacyBinding bool) (bool, error) {
	op := reserve
	if legacyBinding {
		op = legacy
	}
	d := decide(account, http.Header{"Session-Id": {scoped}}, false, op)
	if err := d.Check(); err != nil {
		return false, err
	}
	if d.pin != nil {
		return d.pin.release, nil
	}
	return d.Rust, nil
}

func decide(account int64, h http.Header, independent bool, op routeOperation) Decision {
	p := current()
	if p == disabled {
		return Decision{}
	}
	if p == invalid {
		return failedDecision("invalid rollout")
	}
	selected := op != legacy && (p.Mode == "all" || p.selected[account])
	s := strings.TrimSpace(h.Get("session-id"))
	if s == "" {
		s = strings.TrimSpace(h.Get("session_id"))
	}
	if s == "" {
		s = strings.TrimSpace(h.Get("thread-id"))
	}
	if independent || s == "" {
		return Decision{Rust: selected, independent: independent}
	}
	now := time.Now()
	path := os.Getenv(RolloutEnv)
	key := sessionKey(path, account, s)
	if shared := sharedStore.Load(); shared != nil && shared.path == path {
		return shared.decide(key, selected, op)
	}
	routes.Lock()
	defer routes.Unlock()
	pin := routes.pinned[key]
	if pin != nil && now.Sub(pin.last) < pinIdle {
		first := false
		if op != lookup {
			pin.last = now
		}
		if op == sendAttempt {
			first = !pin.started
			pin.claimed = pin.started
			pin.started = true
		}
		return Decision{Rust: pin.rust, key: key, pin: pin, first: first}
	}
	if op == lookup {
		return Decision{Rust: selected}
	}
	if pin != nil {
		delete(routes.pinned, key)
	}
	if !now.Before(routes.sweep) {
		for k, v := range routes.pinned {
			if now.Sub(v.last) >= pinIdle {
				delete(routes.pinned, k)
			}
		}
		routes.sweep = now.Add(time.Minute)
	}
	if len(routes.pinned) >= maxPins {
		return failedDecision("local session capacity exhausted")
	}
	pin = &sessionPin{rust: selected, release: selected, started: op == sendAttempt, last: now}
	routes.pinned[key] = pin
	return Decision{Rust: selected, key: key, pin: pin, first: op == sendAttempt}
}

func (d Decision) Check() error {
	return d.routeErr
}

func (d Decision) Fallback(ctx context.Context, err error, provedFresh bool) bool {
	if !d.Rust || err == nil {
		return false
	}
	allowed := d.routeErr == nil && ctx.Err() == nil && safeToFallback(err)
	if !d.independent {
		allowed = allowed && provedFresh && d.first && d.pin != nil
		if allowed && d.store != nil {
			allowed = d.moveStored(ctx)
		} else if allowed {
			routes.Lock()
			allowed = routes.pinned[d.key] == d.pin && !d.pin.claimed
			if allowed {
				d.pin.rust = false
				d.pin.claimed = true
			}
			routes.Unlock()
		}
	}
	if !allowed {
		stats.blocked.Add(1)
		return false
	}
	stats.fallback.Add(1)
	switch {
	case errors.Is(err, errUnavailable):
		stats.unavailable.Add(1)
	case errors.Is(err, errRecovering):
		stats.held.Add(1)
	default:
		stats.beforeSend.Add(1)
	}
	return true
}
