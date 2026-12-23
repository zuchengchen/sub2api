package codextransport

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func rolloutFile(t *testing.T, data string) func(string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "policy")
	t.Setenv(RolloutEnv, file)
	publish := func(data string) {
		t.Helper()
		if err := os.WriteFile(file+".tmp", []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(file+".tmp", file); err != nil {
			t.Fatal(err)
		}
		cache.Store(nil)
	}
	publish(data)
	return publish
}

func TestRustTransportRolloutIsStrict(t *testing.T) {
	t.Setenv(RolloutEnv, "")
	if Enabled(1) || Plan(1, nil, true).Rust {
		t.Fatal("unexpected default rollout")
	}
	publish := rolloutFile(t, `{"mode":"off"}`)
	for _, bad := range []string{`{}`, `{"mode":"off","mode":"all"}`, `{"Mode":"all"}`, `{"mode":"all","extra":1}`, `{"mode":"all"}{}`, `{"mode":"all","accounts":[4]}`, `{"mode":"selected","accounts":[1,1]}`, `{"mode":"selected","accounts":[0]}`, `{"mode":"selected"}`, `{"mode":"all","accounts":null}`} {
		publish(bad)
		if d := Plan(1, nil, true); d.Check() == nil || d.Fallback(t.Context(), errUnavailable, true) {
			t.Fatalf("accepted %q", bad)
		}
	}
	publish(`{"mode":"all"}`)
	path := os.Getenv(RolloutEnv)
	if err := os.Chmod(path, 0666); err != nil {
		t.Fatal(err)
	}
	if readPolicy(path) != invalid {
		t.Fatal("writable policy")
	}
	if err := os.Symlink(path, path+".link"); err != nil {
		t.Fatal(err)
	}
	if readPolicy(path+".link") != invalid {
		t.Fatal("symlink policy")
	}
}

func TestTransportFallbackSessionPin(t *testing.T) {
	publish := rolloutFile(t, `{"mode":"selected","accounts":[12]}`)
	h := http.Header{"Session-Id": {"synthetic-a"}}
	if Target(11, h) || !Target(12, h) {
		t.Fatal("account partition")
	}
	if Plan(11, h, false).Rust {
		t.Fatal("wrong transport")
	}
	initial := Plan(12, h, false)
	if !initial.Rust || !initial.Fallback(t.Context(), fmt.Errorf("wrapped: %w", errUnavailable), true) ||
		initial.Fallback(t.Context(), errUnavailable, true) || Target(12, h) {
		t.Fatal("fallback is not single-use")
	}
	publish(`{"mode":"all"}`)
	if Plan(12, h, false).Rust || Plan(11, h, false).Rust {
		t.Fatal("migrated previous sessions")
	}
	h.Set("Session-Id", "synthetic-b")
	if !Plan(12, h, false).Rust {
		t.Fatal("new session did not recover")
	}
	publish(`{"mode":"off"}`)
	if !Target(12, h) || !Plan(12, h, false).Rust || Plan(12, nil, true).Rust {
		t.Fatal("active session must drain across rollout change")
	}
}

func TestTransportFallbackConcurrentClaim(t *testing.T) {
	rolloutFile(t, `{"mode":"all"}`)
	h := http.Header{"Thread-Id": {"same"}}
	first := Plan(25, h, false)
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			d := Plan(25, h, false)
			if !d.Rust || d.first || d.Fallback(t.Context(), errUnavailable, true) {
				t.Error("overlapping claim allowed")
			}
		})
	}
	wg.Wait()
	if first.Fallback(t.Context(), errUnavailable, true) || !Target(25, h) {
		t.Fatal("moved a claimed session")
	}
}

func TestTransportFallbackRequiresPositiveUnsentProof(t *testing.T) {
	rolloutFile(t, `{"mode":"all"}`)
	d := Plan(1, nil, true)
	for _, raw := range []string{
		`{"code":"timeout","unsent":true}`, `{"code":"proxy","unsent":true}`,
		`{"code":"tls","unsent":true}`, `{"code":"connect","unsent":false}`,
		`{"code":"connect","unsent":false,"unsent":true}`, `{"code":"connect","Unsent":true}`,
		`{"code":"connect","un\u0073ent":false,"unsent":true}`, `{"code":"connect","unsent":true`,
		`{"code":"connect","unsent":true,"message":"sensitive"}`,
	} {
		if err := remoteError([]byte(raw), true); !IsTransportError(err) || d.Fallback(t.Context(), err, true) {
			t.Fatalf("replayed %s", raw)
		}
	}
	for _, err := range []error{errInterrupted, errPeer, errProtocol, context.Canceled, context.DeadlineExceeded, errors.New("unavailable")} {
		if d.Fallback(t.Context(), err, true) {
			t.Fatalf("replayed %v", err)
		}
	}
	for _, code := range []string{"http", "http_body", "websocket", "ws_rejection_incomplete", "protocol", "ipc", "unsupported_ipc", "unknown-sensitive"} {
		raw := fmt.Appendf(nil, `{"code":"%s","unsent":true}`, code)
		want := "Codex transport: " + code
		if code == "unknown-sensitive" {
			want = errInterrupted.Error()
		}
		for _, initial := range []bool{true, false} {
			err := remoteError(raw, initial)
			if !IsTransportError(err) || err.Error() != want || d.Fallback(t.Context(), err, true) {
				t.Fatalf("invalid diagnostic or fallback for %s, initial=%t", code, initial)
			}
		}
	}
	for _, code := range []string{"connect", "timeout_before_send"} {
		raw := fmt.Appendf(nil, `{"code":"%s","unsent":true}`, code)
		if !d.Fallback(t.Context(), remoteError(raw, true), true) || d.Fallback(t.Context(), remoteError(raw, false), true) {
			t.Fatal(code)
		}
	}
	if Plan(1, nil, false).Fallback(t.Context(), errUnavailable, true) {
		t.Fatal("missing pin")
	}
	if Plan(1, http.Header{"Session-Id": {"cursor"}}, false).Fallback(t.Context(), errUnavailable, false) {
		t.Fatal("continuation")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if d.Fallback(ctx, errUnavailable, true) {
		t.Fatal("retried canceled request")
	}
}

func TestRustTransportProfileAndRouteFrozenBeforeHandoff(t *testing.T) {
	publish := rolloutFile(t, `{"mode":"off"}`)
	h := http.Header{"Session-Id": {"scoped"}}
	if ReleaseProfile(7, "scoped") {
		t.Fatal("unexpected release")
	}
	publish(`{"mode":"all"}`)
	if Plan(7, h, false).Rust || ReleaseProfile(7, "scoped") {
		t.Fatal("migrated during build")
	}
	if !ReleaseProfile(8, "scoped") || !ReleaseProfile(8, "scoped") {
		t.Fatal("account collision")
	}
	publish(`{"mode":"off"}`)
	first := Plan(8, h, false)
	if !first.Rust || !first.Fallback(t.Context(), errUnavailable, true) {
		t.Fatal("identity lookup consumed first send")
	}
	if Target(8, h) || !ReleaseProfile(8, "scoped") {
		t.Fatal("changed protocol mid-session")
	}
	if ReleaseProfile(8, "new") {
		t.Fatal("new session ignored rollback")
	}
}
