package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

const (
	openAIWSEdgeBackoffReason           = "edge_backoff"
	openAIWSEdgeBackoffFailureThreshold = 2
	openAIWSEdgeBackoffMaxEntries       = 4096
	openAIWSEdgeBackoffMaxDelay         = time.Minute
)

// This is local transport policy, not an upstream limit or account penalty.
// Only the fresh-dial path can return this hint. Native ingress must recheck
// bridge eligibility or tell the client to retry. It must never mark the
// logical WS session disabled, evict a healthy socket, or consume a 403 strike.
var errOpenAIWSEdgeBackoff = errors.New("upstream websocket edge backoff active")

type openAIWSEdgeBackoffKey [sha256.Size]byte

// Inputs are used transiently by the key builder and are never retained by the
// registry. Resolve these from the actual dial AFTER HeadersFactory/auth refresh.
// Egress must distinguish explicit direct, managed proxy (including credential
// changes), environment proxy, and a known transport route. Unknown is not a
// shared egress. Transport must be a stable fingerprint of the actual dialer,
// TLS/wire profile, relevant handshake settings and credential mode, not turn IDs.
// CredentialGeneration must change with the effective bearer/cookie credential.
// UserID/APIKeyID come from authenticated server context, never client headers.
type openAIWSEdgeBackoffScope struct {
	AccountID            int64
	CredentialOwnerID    int64
	CredentialNamespace  string
	UserID               int64
	APIKeyID             int64
	GroupID              int64
	Egress               string
	Target               string
	CredentialGeneration string
	Transport            string
}

// Incomplete attribution opts out instead of merging unrelated callers under
// zero IDs, empty proxy strings or an "unknown" route. Length prefixes prevent
// boundary collisions even when opaque input components contain separators.
func makeOpenAIWSEdgeBackoffKey(scope openAIWSEdgeBackoffScope) (openAIWSEdgeBackoffKey, bool) {
	if scope.AccountID <= 0 || scope.CredentialOwnerID <= 0 || scope.UserID <= 0 || scope.APIKeyID <= 0 || scope.GroupID < 0 ||
		strings.TrimSpace(scope.Egress) == "" || strings.EqualFold(strings.TrimSpace(scope.Egress), "unknown") ||
		strings.TrimSpace(scope.Target) == "" || strings.TrimSpace(scope.CredentialGeneration) == "" || strings.TrimSpace(scope.Transport) == "" {
		return openAIWSEdgeBackoffKey{}, false
	}
	h := sha256.New()
	_, _ = h.Write([]byte("openai-ws-edge-backoff-v1"))
	var buf [8]byte
	for _, id := range []int64{scope.AccountID, scope.CredentialOwnerID, scope.UserID, scope.APIKeyID, scope.GroupID} {
		binary.BigEndian.PutUint64(buf[:], uint64(id))
		_, _ = h.Write(buf[:])
	}
	for _, value := range []string{scope.CredentialNamespace, scope.Egress, scope.Target, scope.CredentialGeneration, scope.Transport} {
		binary.BigEndian.PutUint64(buf[:], uint64(len(value)))
		_, _ = h.Write(buf[:])
		_, _ = h.Write([]byte(value))
	}
	var key openAIWSEdgeBackoffKey
	copy(key[:], h.Sum(nil))
	return key, true
}

type openAIWSEdgeBackoffSettings struct {
	Disabled      bool
	FailureWindow time.Duration
	BaseDelay     time.Duration
	MaxDelay      time.Duration
	JitterRatio   float64
	// ProbeTimeout should be the existing configured dial deadline. The lease
	// supplies a context enforcing this bound; callers MUST dial with it.
	ProbeTimeout time.Duration
	MaxEntries   int
}

type openAIWSEdgeBackoffEntry struct {
	epoch         uint64
	failures      int
	windowStart   time.Time
	blockedUntil  time.Time
	adaptiveUntil time.Time // only a proven, HTTP-originated equivalent request may use this extension
	adaptiveStep  uint8
	probeUntil    time.Time
	activeUntil   time.Time
	lastTouched   time.Time
	inFlight      int
	confirmation  chan struct{} // transient notification, closed on the next dial completion
}

// Only digests, counters, timestamps and a per-key notification channel live here.
// No accounts, credentials, requests, responses, contexts or session flags are
// cached. It has no background goroutine and no relationship to the session
// disable registry or proxy/account scheduling health.
type openAIWSEdgeBackoff struct {
	mu       sync.Mutex
	settings openAIWSEdgeBackoffSettings
	entries  map[openAIWSEdgeBackoffKey]*openAIWSEdgeBackoffEntry
	epoch    uint64
}

func newOpenAIWSEdgeBackoff(settings openAIWSEdgeBackoffSettings) *openAIWSEdgeBackoff {
	if settings.FailureWindow <= 0 {
		settings.FailureWindow = time.Minute
	}
	if settings.MaxDelay <= 0 || settings.MaxDelay > openAIWSEdgeBackoffMaxDelay {
		settings.MaxDelay = openAIWSEdgeBackoffMaxDelay
	}
	if settings.BaseDelay <= 0 {
		settings.BaseDelay = 30 * time.Second
	}
	if settings.BaseDelay > settings.MaxDelay {
		settings.BaseDelay = settings.MaxDelay
	}
	if math.IsNaN(settings.JitterRatio) || settings.JitterRatio <= 0 || settings.JitterRatio >= 1 {
		settings.JitterRatio = 0.2
	}
	if settings.ProbeTimeout <= 0 {
		settings.ProbeTimeout = 10 * time.Second
	}
	if settings.MaxEntries <= 0 || settings.MaxEntries > openAIWSEdgeBackoffMaxEntries {
		settings.MaxEntries = openAIWSEdgeBackoffMaxEntries
	}
	return &openAIWSEdgeBackoff{settings: settings, entries: make(map[openAIWSEdgeBackoffKey]*openAIWSEdgeBackoffEntry)}
}

// A lease represents one actual fresh dial. Finish must be called exactly once
// on every exit, including cancellation and errors other than 403. It is safe
// to call it defensively more than once: repeated results cannot count twice.
// A lease never retains key-construction inputs or upstream errors.
type openAIWSEdgeDialLease struct {
	registry     *openAIWSEdgeBackoff
	key          openAIWSEdgeBackoffKey
	entry        *openAIWSEdgeBackoffEntry
	epoch        uint64
	probe        bool
	confirm      bool
	adaptive     bool
	native       bool
	observed     bool // this rejection was counted in the current epoch
	tripped      bool // published by Finish to the caller responsible for this dial
	blockedUntil time.Time
	ctx          context.Context
	cancel       context.CancelFunc
	once         sync.Once
}

func (l *openAIWSEdgeDialLease) Context() context.Context {
	if l == nil || l.ctx == nil {
		return context.Background()
	}
	return l.ctx
}

// Acquire is called after connection reuse has been attempted, immediately
// before a fresh eligible WS handshake. bypass means this request may take its
// already-authorized HTTP fallback; it does not manufacture an upstream 403.
// Nil/disabled/unscoped/capacity-limited registries fail open. Canceled requests
// also keep their original context and must not become HTTP fallback attempts.
func (b *openAIWSEdgeBackoff) Acquire(ctx context.Context, key openAIWSEdgeBackoffKey, now time.Time) (*openAIWSEdgeDialLease, bool) {
	lease, bypass, _ := b.acquire(ctx, key, now, false)
	return lease, bypass
}

// A first confirmed failure is insufficient to bridge. Let one foreground dial
// confirm it while concurrent arrivals wait briefly for the same outcome.
// There is no wait or extra serialization for a healthy route.
func (b *openAIWSEdgeBackoff) acquire(ctx context.Context, key openAIWSEdgeBackoffKey, now time.Time, native bool) (lease *openAIWSEdgeDialLease, bypass bool, wait <-chan struct{}) {
	return b.acquireForDial(ctx, key, now, native, nil)
}

// Take the reason and deadline under the same lock as admission. Looking up
// the entry after unlocking could report another caller's probe or cooldown.
func (b *openAIWSEdgeBackoff) acquireForDial(ctx context.Context, key openAIWSEdgeBackoffKey, now time.Time, native bool, decision *OpenAIWSRecoveryDetail) (lease *openAIWSEdgeDialLease, bypass bool, wait <-chan struct{}) {
	return b.acquireTransport(ctx, key, now, native, false, decision)
}

func (e *openAIWSEdgeBackoffEntry) notify() {
	if e.confirmation != nil {
		close(e.confirmation)
		e.confirmation = nil
	}
}

func (e *openAIWSEdgeBackoffEntry) changed() <-chan struct{} {
	if e.confirmation == nil {
		e.confirmation = make(chan struct{})
	}
	return e.confirmation
}

// The adaptive extension changes only HTTP fresh-dial admission. Ordinary
// traffic retains the original deadline and can restore the route for all
// eligible callers by succeeding on the same exclusive probe.
func (b *openAIWSEdgeBackoff) acquireTransport(ctx context.Context, key openAIWSEdgeBackoffKey, now time.Time, native, adaptive bool, decision *OpenAIWSRecoveryDetail) (lease *openAIWSEdgeDialLease, bypass bool, wait <-chan struct{}) {
	if ctx == nil {
		ctx = context.Background()
	}
	adaptive = adaptive && !native
	lease = &openAIWSEdgeDialLease{ctx: ctx, native: native, adaptive: adaptive}
	if b == nil || b.settings.Disabled || key == (openAIWSEdgeBackoffKey{}) || ctx.Err() != nil {
		return lease, false, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	entry := b.entries[key]
	if entry == nil {
		if !b.makeRoomLocked(now) {
			return lease, false, nil
		}
		b.epoch++
		entry = &openAIWSEdgeBackoffEntry{epoch: b.epoch}
		b.entries[key] = entry
	}
	entry.lastTouched = now
	if now.Before(entry.probeUntil) {
		if decision != nil {
			*decision = OpenAIWSRecoveryDetail{Cause: OpenAIWSEdgeProbePending}
		}
		if native {
			wait = entry.changed()
		}
		return nil, true, wait
	}
	extended := adaptive && !now.Before(entry.blockedUntil) && now.Before(entry.adaptiveUntil)
	if now.Before(entry.blockedUntil) || extended {
		if decision != nil {
			*decision = OpenAIWSRecoveryDetail{Cause: OpenAIWSEdgeCooldown}
			if extended {
				// A local HTTP transport preference is not a user retry deadline.
				decision.HTTPBackoff = "adaptive"
			} else {
				decision.retryAt = entry.blockedUntil
				decision.captureDelay(now)
			}
		}
		return nil, true, nil
	}
	probe := !entry.blockedUntil.IsZero()
	if probe || (entry.inFlight > 0 && !now.Before(entry.activeUntil)) {
		// Supersede an expired lease. Its eventual completion must not
		// release a newer confirmation or reset a fresh cooldown.
		b.epoch++
		entry.epoch = b.epoch
		entry.inFlight = 0
		entry.notify()
	}
	if probe {
		entry.probeUntil = now.Add(b.settings.ProbeTimeout)
	} else {
		// Dials admitted before the first rejection may still be in
		// flight. Do not add a confirmation until these have finished.
		if entry.failures > 0 && entry.inFlight > 0 {
			if decision != nil {
				*decision = OpenAIWSRecoveryDetail{Cause: OpenAIWSEdgeConfirmationPending}
			}
			if native {
				return nil, false, entry.changed()
			}
			// HTTP can use its own safe fallback. More restrictive requests
			// must wait for the confirmation to finish before rechecking.
			return nil, true, entry.changed()
		}
		if !entry.windowStart.IsZero() && (now.Before(entry.windowStart) || now.Sub(entry.windowStart) >= b.settings.FailureWindow) {
			entry.failures = 0
			entry.windowStart = time.Time{}
		}
		lease.confirm = entry.failures > 0
	}
	// Confirmation and recovery must stop using their dial slot by the
	// lease expiry, even when acquisition has a later deadline.
	if probe || lease.confirm {
		lease.ctx, lease.cancel = context.WithTimeout(ctx, b.settings.ProbeTimeout)
	} else {
		lease.ctx = ctx
	}
	// The registry uses this same finite lease bound only for capacity eviction;
	// it never cancels an ordinary dial or treats an old result as current.
	entry.activeUntil = now.Add(b.settings.ProbeTimeout)
	entry.inFlight++
	lease.registry, lease.key, lease.entry, lease.epoch, lease.probe = b, key, entry, entry.epoch, probe
	return lease, false, nil
}

func (l *openAIWSEdgeDialLease) Finish(err error, now time.Time) {
	if l == nil {
		return
	}
	l.once.Do(func() {
		canceled := l.ctx != nil && l.ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
		if l.cancel != nil {
			defer l.cancel()
		}
		b := l.registry
		if b == nil {
			return
		}
		edge := !canceled && openAIWSEdgeBackoffEligibleFailure(err)
		if edge {
			// A redirected handshake may no longer represent our selected
			// credential or endpoint. Do not update the original route.
			dial, _ := openAIWSDialForbidden(err)
			edge = openAIWSDialAuthAttemptUnchanged(dial) && (!l.native || dial.ResponseHeaders.Get("Retry-After") == "")
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		entry := b.entries[l.key]
		if entry != l.entry || entry.epoch != l.epoch {
			return
		}
		entry.notify()
		entry.inFlight--
		entry.lastTouched = now
		if l.probe {
			entry.probeUntil = time.Time{}
		}
		if !canceled && err == nil {
			if l.probe && entry.adaptiveStep != 0 {
				recordOpenAIWSEdgeAction("adaptive_recovered")
			}
			delete(b.entries, l.key)
			return
		}
		if !edge {
			// Cancellations and other failure classes neither count nor extend
			// the cooldown. A failed/canceled probe releases its exclusive slot.
			// A different failure breaks the run of consecutive rejections.
			if !canceled {
				entry.failures = 0
				entry.windowStart = time.Time{}
			}
			if l.probe || (entry.inFlight == 0 && entry.failures == 0 && entry.blockedUntil.IsZero()) {
				delete(b.entries, l.key)
			}
			return
		}
		if !l.probe && (entry.windowStart.IsZero() || now.Before(entry.windowStart) || now.Sub(entry.windowStart) >= b.settings.FailureWindow) {
			entry.failures = 0
			entry.windowStart = now
		}
		if !l.native && !l.probe && entry.failures == 0 {
			for range entry.inFlight {
				recordOpenAIWSEdgeAction("http_inflight_at_first_rejection")
			}
		}
		entry.failures++
		l.observed = true
		if l.probe || entry.failures >= openAIWSEdgeBackoffFailureThreshold {
			l.tripped = true
			entry.failures = openAIWSEdgeBackoffFailureThreshold
			b.epoch++
			entry.epoch = b.epoch
			entry.inFlight = 0
			delay := b.delay(l.key, entry.epoch)
			entry.blockedUntil = now.Add(delay)
			l.blockedUntil = entry.blockedUntil
			// Only eligible HTTP probes can extend protection. Neither
			// redirects nor provider wait advice constitute such evidence.
			dial, _ := openAIWSDialForbidden(err)
			if l.probe && l.adaptive && dial.ResponseHeaders.Get("Retry-After") == "" {
				entry.adaptiveStep = min(entry.adaptiveStep+1, 2)
				// With the default settings: 30s ±20%, 45s ±20%,
				// then 60s. Clamp after jitter even with custom settings.
				protection := min(b.settings.MaxDelay, delay+delay/2)
				if entry.adaptiveStep == 2 {
					protection = min(b.settings.MaxDelay, 2*b.settings.BaseDelay)
				}
				if protection > delay {
					entry.adaptiveUntil = now.Add(protection)
					recordOpenAIWSEdgeAction("adaptive_extend")
				}
			} else {
				entry.adaptiveStep = 0
				entry.adaptiveUntil = time.Time{}
			}
		}
	})
}

// An empty 403, text/plain or a CDN header in isolation says nothing about
// who rejected the request. Require all three headers on a complete, empty
// response. In particular, never promote a truncated permission error.
var openAIWSEdgeRayID = regexp.MustCompile(`^[a-fA-F0-9]{16}-[A-Z]{3}$`)

func openAIWSEmptyEdgeRejection(err *openAIWSDialError) bool {
	h := err.ResponseHeaders
	if len(h.Values("Server")) != 1 || len(h.Values("Cf-Ray")) != 1 || len(h.Values("Content-Type")) != 1 ||
		!strings.EqualFold(strings.TrimSpace(h.Get("Server")), "cloudflare") || !openAIWSEdgeRayID.MatchString(strings.TrimSpace(h.Get("Cf-Ray"))) {
		return false
	}
	media, _, parseErr := mime.ParseMediaType(h.Get("Content-Type"))
	if parseErr != nil || media != "text/plain" {
		return false
	}
	var handshake *openAIWSHandshakeError
	return !errors.As(err, &handshake) || handshake == nil || !handshake.modelBodyIncomplete
}

// A structured 403 must retain the existing credential/permission policy even
// if a proxy also added cf-mitigated. Treat truncated JSON as unknown rather
// than promoting a clipped authorization failure into an edge transport hint.
func openAIWSEdgeBackoffEligibleFailure(err error) bool {
	dialErr, ok := openAIWSDialForbidden(err)
	if !ok || dialErr.StatusCode != http.StatusForbidden || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	body := bytes.TrimSpace(dialErr.ResponseBody)
	if len(dialErr.ResponseBody) == 0 {
		return openAIWSEmptyEdgeRejection(dialErr)
	}
	if len(body) == 0 || gjson.ValidBytes(body) || body[0] == '{' || body[0] == '[' {
		return false
	}
	// Cross-request suppression requires affirmative edge evidence. The older
	// per-request fallback deliberately also handles unknown text/empty 403s;
	// those rejections must not acquire a broader transport-health meaning.
	lower := strings.ToLower(string(body))
	isHTML := strings.HasPrefix(lower, "<html") || strings.HasPrefix(lower, "<!doctype html") || strings.HasPrefix(lower, "<head")
	if !isHTML {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(dialErr.ResponseHeaders.Get("cf-mitigated")), "challenge") ||
		isCloudflareBotBlockResponse(body) || isOpenAIEdgeChallenge403(body)
}

// Deterministic keyed jitter avoids shared RNG state and synchronizing routes.
// The epoch changes on each trip; retries never grow into a long-lived disable.
func (b *openAIWSEdgeBackoff) delay(key openAIWSEdgeBackoffKey, epoch uint64) time.Duration {
	var seed [sha256.Size + 8]byte
	copy(seed[:], key[:])
	binary.BigEndian.PutUint64(seed[sha256.Size:], epoch)
	digest := sha256.Sum256(seed[:])
	unit := float64(binary.BigEndian.Uint64(digest[:8])>>11) / (1 << 53)
	factor := 1 + b.settings.JitterRatio*(2*unit-1)
	delay := time.Duration(float64(b.settings.BaseDelay) * factor)
	if delay <= 0 {
		delay = time.Nanosecond
	}
	if delay > b.settings.MaxDelay {
		delay = b.settings.MaxDelay
	}
	return delay
}

func (b *openAIWSEdgeBackoff) makeRoomLocked(now time.Time) bool {
	if len(b.entries) < b.settings.MaxEntries {
		return true
	}
	// Do not erase live protection under pressure. An untracked caller
	// may still dial, but cannot evict another scope's active protection
	// and cannot authorize speculative work without a tracked key.
	var oldestKey openAIWSEdgeBackoffKey
	var oldest *openAIWSEdgeBackoffEntry
	for key, entry := range b.entries {
		if (entry.inFlight > 0 && now.Before(entry.activeUntil)) || now.Before(entry.blockedUntil) ||
			now.Before(entry.adaptiveUntil) || now.Before(entry.probeUntil) ||
			(entry.failures == 1 && now.Before(entry.windowStart.Add(b.settings.FailureWindow))) {
			continue
		}
		if oldest == nil || entry.lastTouched.Before(oldest.lastTouched) {
			oldest, oldestKey = entry, key
		}
	}
	if oldest == nil {
		return false
	}
	oldest.notify()
	delete(b.entries, oldestKey)
	return true
}
