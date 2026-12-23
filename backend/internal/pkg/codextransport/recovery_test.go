package codextransport

import (
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestTransportFallbackGradualRecovery(t *testing.T) {
	w := new(workerRecovery)
	now := time.Now()
	failed, _ := w.acquire(now, true)
	w.finish(now, failed, errUnavailable)
	if _, ok := w.acquire(now, true); ok {
		t.Fatal("no cooldown")
	}
	if p, ok := w.acquire(now, false); !ok || p.probe {
		t.Fatal("blocked continuation")
	}
	now = now.Add(minBackoff)
	p, ok := w.acquire(now, true)
	if !ok || !p.probe {
		t.Fatal("missing first probe")
	}
	w.finish(now, p, errUnavailable)
	now = now.Add(minBackoff)
	if _, ok = w.acquire(now, true); ok {
		t.Fatal("no increasing delay")
	}
	w.finish(now, failed, nil)
	now = now.Add(minBackoff)
	for _, want := range []int{1, 2, 4, 8} {
		var wg sync.WaitGroup
		var calls atomic.Int64
		done := make(chan struct{})
		issued := sync.WaitGroup{}
		issued.Add(64)
		for range 64 {
			wg.Go(func() {
				p, ok := w.acquire(now, true)
				if ok {
					calls.Add(1)
				}
				issued.Done()
				<-done
				if ok {
					w.finish(now, p, nil)
				}
			})
		}
		issued.Wait()
		close(done)
		wg.Wait()
		if got := calls.Load(); got != int64(want) {
			t.Fatalf("accepted %d, want %d", got, want)
		}
	}
	if w.limit != 0 || w.backoff != 0 || w.probing != 0 {
		t.Fatal("incomplete recovery")
	}
}

func TestTransportFallbackHeldBeforeDial(t *testing.T) {
	rolloutFile(t, `{"mode":"all"}`)
	reset := func() {
		localWorker.Lock()
		localWorker.limit, localWorker.probing, localWorker.successes = 0, 0, 0
		localWorker.backoff = 0
		localWorker.generation++
		localWorker.Unlock()
		stats.outage.Store(0)
	}
	reset()
	t.Cleanup(reset)
	stable := http.Header{"Session-Id": {"active"}}
	Plan(2, stable, false)
	d := Plan(2, nil, true)
	if err := d.attempt(t.Context(), false, func() error { return errUnavailable }); err != errUnavailable {
		t.Fatal(err)
	}
	localWorker.Lock()
	localWorker.next = time.Now().Add(time.Hour)
	localWorker.Unlock()
	h := http.Header{"Session-Id": {"new"}}
	fresh := Plan(2, h, false)
	call := func() error { t.Fatal("unexpected IPC handoff"); return nil }
	err := fresh.attempt(t.Context(), true, call)
	if err != errRecovering || !fresh.Fallback(t.Context(), err, true) || Target(2, h) {
		t.Fatal("unproven held request or lost pin")
	}
	if d.Fallback(t.Context(), errors.Join(errUnavailable, errInterrupted), true) {
		t.Fatal("ambiguous error replayed")
	}
	continuation := Plan(2, stable, false)
	if err := continuation.attempt(t.Context(), true, func() error { return errInterrupted }); err != errInterrupted || continuation.Fallback(t.Context(), err, true) || !Target(2, stable) {
		t.Fatal("replayed active session")
	}
}

func TestTransportFallbackDoesNotDivertForUpstreamError(t *testing.T) {
	w := new(workerRecovery)
	now := time.Now()
	for _, err := range []error{errPeer, errProtocol, errInterrupted, remoteError([]byte(`{"code":"connect","unsent":true}`), true)} {
		p, ok := w.acquire(now, true)
		if !ok || p.probe {
			t.Fatal("cross-account diversion")
		}
		w.finish(now, p, err)
	}
	if w.limit != 0 {
		t.Fatal("upstream error disabled local worker")
	}
}
