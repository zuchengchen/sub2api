package codextransport

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// The circuit protects the local worker only. An upstream outage on one
// account must never divert an unrelated account or a pinned session.
var localWorker workerRecovery
var errRecovering = &transportError{code: "local service recovering", verifiedUnsent: true}

type workerRecovery struct {
	sync.Mutex
	generation                uint64
	next                      time.Time
	backoff                   time.Duration
	limit, probing, successes int
}

const (
	minBackoff = 250 * time.Millisecond
	maxBackoff = 4 * time.Second
	maxProbes  = 8
)

type permit struct {
	generation uint64
	probe      bool
}

// Existing sessions and non-replayable requests always retain their route.
// Only new, independently recoverable traffic can be held before local dial.
func (w *workerRecovery) acquire(now time.Time, movable bool) (permit, bool) {
	w.Lock()
	defer w.Unlock()
	p := permit{generation: w.generation}
	if w.limit == 0 {
		return p, true
	}
	if now.Before(w.next) || w.probing >= w.limit {
		return p, !movable
	}
	w.probing++
	p.probe = true
	return p, true
}

func (w *workerRecovery) finish(now time.Time, p permit, err error) {
	w.Lock()
	defer w.Unlock()
	// A late completion from a previous outage can't restore the worker.
	if p.generation != w.generation {
		return
	}
	if p.probe {
		w.probing--
	}
	if err == errUnavailable {
		if w.limit != 0 && !p.probe && now.Before(w.next) {
			return
		}
		w.generation++
		w.limit, w.probing, w.successes = 1, 0, 0
		w.backoff = min(maxBackoff, max(minBackoff, w.backoff*2))
		w.next = now.Add(w.backoff)
		stats.outage.CompareAndSwap(0, now.UnixMilli())
		return
	}
	if !p.probe || err != nil {
		return
	}
	w.successes++
	if w.successes < w.limit {
		return
	}
	w.successes = 0
	if w.limit < maxProbes {
		w.limit *= 2
		return
	}
	w.generation++
	w.limit, w.probing, w.backoff = 0, 0, 0
	if t := stats.outage.Swap(0); t > 0 {
		stats.recovered.Add(1)
		stats.duration.Add(uint64(max(int64(0), now.UnixMilli()-t)))
	}
}

// attempt runs exactly one exchange. A denied probe never enters the IPC
// client. Fallback still has to atomically claim the session before using Go.
func (d Decision) attempt(ctx context.Context, provedFresh bool, exchange func() error) error {
	if err := d.Check(); err != nil {
		return err
	}
	if !d.Rust || ctx.Err() != nil {
		return errInterrupted
	}
	p, ok := localWorker.acquire(time.Now(), d.independent || (provedFresh && d.first && d.pin != nil))
	if !ok {
		return errRecovering
	}
	err := exchange()
	localWorker.finish(time.Now(), p, err)
	return err
}

func (d Decision) OpenHTTP(ctx context.Context, req Request, body []byte, fresh bool) (*http.Response, error) {
	var resp *http.Response
	err := d.attempt(ctx, fresh, func() error {
		var err error
		resp, err = OpenHTTP(ctx, req, body)
		return err
	})
	return resp, err
}

func (d Decision) OpenWS(ctx context.Context, req Request, fresh bool) (*WS, Upgrade, error) {
	var conn *WS
	var upgrade Upgrade
	var upgradeErr error
	err := d.attempt(ctx, fresh, func() error {
		var err error
		conn, upgrade, err = OpenWS(ctx, req)
		if upgrade.Status != 0 && !upgrade.Incomplete {
			// A complete upgrade rejection proves that the worker responded.
			// Preserve the caller's HTTP rejection separately.
			upgradeErr = err
			return nil
		}
		return err
	})
	if err == nil {
		err = upgradeErr
	}
	return conn, upgrade, err
}
