//go:build integration && embed

package integration

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/timezone"
	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type codexPeerResult struct {
	first   time.Time
	elapsed time.Duration
	err     error
}

// Measure the first nonempty text on the actual downstream connection.
// These fixtures send only response.created and a single completed output.
func (f *codexIntegrationGateway) faultPeerCall(ctx context.Context, user int, marker string, denied bool) (result codexPeerResult) {
	start := time.Now()
	events := 0
	observe := func(data []byte) error {
		events++
		switch {
		case events == 1 && gjson.GetBytes(data, "type").Str == "response.created":
			return nil
		case events == 2 && gjson.GetBytes(data, "type").Str == "response.completed" &&
			gjson.GetBytes(data, "response.id").Str == "resp_"+marker &&
			gjson.GetBytes(data, "response.output.0.content.0.text").Str == "OK":
			result.first = time.Now()
			result.elapsed = result.first.Sub(start)
			return nil
		default:
			return fmt.Errorf("unexpected event or output at position %d", events)
		}
	}
	if f.mode == "http" {
		resp, err := f.post(ctx, f.keys[user].Key, marker, "/v1/responses")
		if err != nil {
			return codexPeerResult{err: err}
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return codexPeerResult{err: fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)}
		}
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			if line, ok := strings.CutPrefix(scanner.Text(), "data:"); ok {
				if err := observe([]byte(strings.TrimSpace(line))); err != nil {
					return codexPeerResult{err: err}
				}
			}
		}
		if scanner.Err() != nil {
			return codexPeerResult{err: scanner.Err()}
		}
		if events != 2 {
			return codexPeerResult{err: fmt.Errorf("incomplete stream with %d events", events)}
		}
		return result
	}

	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(f.server.URL, "http")+"/v1/responses",
		&websocket.DialOptions{HTTPHeader: codexIntegrationHeaders(f.keys[user].Key)})
	if err != nil {
		return codexPeerResult{err: err}
	}
	defer conn.CloseNow()
	if err := conn.Write(ctx, websocket.MessageText, codexIntegrationPayload(marker, true)); err != nil {
		return codexPeerResult{err: err}
	}
	for events < 2 {
		_, payload, readErr := conn.Read(ctx)
		if denied {
			if readErr == nil || websocket.CloseStatus(readErr) != websocket.StatusTryAgainLater || !strings.Contains(readErr.Error(), "retry") {
				return codexPeerResult{err: fmt.Errorf("expected retryable WS close without output")}
			}
			return result
		}
		if readErr != nil {
			return codexPeerResult{err: readErr}
		}
		if err := observe(payload); err != nil {
			return codexPeerResult{err: err}
		}
	}
	_ = conn.Close(websocket.StatusNormalClosure, "done")
	return result
}

// Read the underlying Redis keys directly. A missing optional cache interface
// must not turn a disabled counter into a successful release check.
func (f *codexIntegrationGateway) assertFaultPeerSlots(t *testing.T, active bool) int64 {
	t.Helper()
	rdb := f.store.redis
	count := func(prefix string, id int64) int64 {
		value, err := rdb.ZCard(t.Context(), prefix+strconv.FormatInt(id, 10)).Result()
		require.NoError(t, err)
		return value
	}
	var users, ingress, account int64
	if active {
		users, account = 1, 1
		if f.mode != "http" {
			ingress, account = 1, 2
		}
	}
	for i := range 2 {
		require.Equal(t, users, count("concurrency:user:", f.users[i].ID))
		require.Equal(t, users, count("concurrency:api_key:", f.keys[i].ID))
		require.Equal(t, ingress, count("concurrency:openai_ws_ingress:api_key:", f.keys[i].ID))
		wait, err := rdb.Get(t.Context(), fmt.Sprintf("concurrency:wait:%d", f.users[i].ID)).Int64()
		if err != redis.Nil {
			require.NoError(t, err)
		}
		require.Zero(t, wait)
	}
	for i, a := range f.accounts {
		wait, err := f.slots.GetAccountWaitingCount(t.Context(), a.ID)
		require.NoError(t, err)
		require.Zero(t, wait)
		if i > 0 {
			require.Zero(t, count("concurrency:account:", a.ID))
		}
	}
	actual := count("concurrency:account:", f.accounts[0].ID)
	require.Equal(t, account, actual)
	return actual
}

func TestCodexFaultConcurrentPeer(t *testing.T) {
	require.NoError(t, timezone.Init("UTC"))
	gin.SetMode(gin.TestMode)
	for _, mode := range []string{"ctx_pool", "passthrough", "http"} {
		t.Run(mode, func(t *testing.T) {
			store := newCodexIntegrationStore(t)
			upstream := newCodexIntegrationUpstream(t)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			const retry = 1500 * time.Millisecond
			primary, peer := mode+"-fault-primary", mode+"-fault-peer"
			waiting, admitted := make(chan time.Time, 1), make(chan time.Time, 1)
			resume, allowPeer := make(chan struct{}), make(chan struct{})
			retryAt := make(chan time.Time, 1)
			var dials, rejected, httpCalls, peerCalls atomic.Int64
			var owner atomic.Int64
			faults := &codexIntegrationFaults{}
			upstream.faults = faults
			wait := func(gate <-chan struct{}) {
				select {
				case <-gate:
				case <-ctx.Done():
					upstream.recordError("peer barrier timed out")
				}
			}
			// On WS, keep the second rejection pending until the other user
			// completes. The healthy user must obtain a third, native handshake.
			if mode != "http" {
				faults.handshake = func(w http.ResponseWriter, r *http.Request) bool {
					upstream.mu.Lock()
					id := upstream.accounts[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
					upstream.mu.Unlock()
					if id == 0 || id != owner.Load() {
						upstream.recordError("unexpected handshake owner")
					}
					switch dials.Add(1) {
					case 1:
					case 2:
						waiting <- time.Now()
						wait(resume)
					case 3:
						peerCalls.Add(1)
						admitted <- time.Now()
						wait(allowPeer)
						return false
					default:
						upstream.recordError("unexpected extra handshake")
					}
					rejected.Add(1)
					w.Header().Set("Server", "cloudflare")
					w.Header().Set("CF-Ray", "9abbccddeeff0011-SEA")
					w.Header().Set("Content-Type", "text/plain")
					w.WriteHeader(http.StatusForbidden)
					return true
				}
			}
			faults.http = func(w http.ResponseWriter, r codexIntegrationRequest) bool {
				arrived := time.Now()
				if r.accountID != owner.Load() {
					upstream.recordError("unexpected HTTP owner")
				}
				if mode != "http" {
					return false
				}
				switch r.marker {
				case peer:
					if peerCalls.Add(1) == 1 {
						admitted <- arrived
						wait(allowPeer)
					}
				case primary:
					switch httpCalls.Add(1) {
					case 1:
						w.Header().Set("Retry-After-Ms", strconv.FormatInt(retry.Milliseconds(), 10))
						w.Header().Set("Content-Type", "application/json")
						issued := time.Now()
						w.WriteHeader(http.StatusServiceUnavailable)
						if _, err := io.WriteString(w, `{"error":{"code":"server_is_overloaded","type":"service_unavailable_error","message":"Our servers are currently overloaded."}}`); err != nil {
							upstream.recordError("cannot deliver overload")
						}
						waiting <- issued
						return true
					case 2:
						retryAt <- arrived
					default:
						upstream.recordError("unexpected retry")
					}
				default:
					upstream.recordError("unexpected HTTP marker")
				}
				return false
			}
			f := newCodexIntegrationGateway(t, store, upstream, mode)
			owner.Store(f.accounts[0].ID)
			if mode != "http" {
				denial := mode + "-fault-first"
				first := f.faultPeerCall(ctx, 0, denial, true)
				require.NoError(t, first.err)
				f.drain(t)
				require.Empty(t, upstream.requestsFor(denial))
				require.EqualValues(t, 1, rejected.Load())
				f.assertFaultPeerSlots(t, false)
			}
			results := func(user int, marker string) <-chan codexPeerResult {
				ch := make(chan codexPeerResult, 1)
				go func() { ch <- f.faultPeerCall(ctx, user, marker, false) }()
				return ch
			}
			at := func(ch <-chan time.Time) time.Time {
				select {
				case stamp := <-ch:
					return stamp
				case <-ctx.Done():
					t.Fatal("missing fault or peer admission")
					return time.Time{}
				}
			}
			mainResult := results(0, primary)
			begin := at(waiting)
			if mode == "http" {
				// The account slot must be returned before sleeping for Retry-After.
				require.Eventually(t, func() bool {
					n, err := f.slots.GetAccountConcurrency(ctx, owner.Load())
					return err == nil && n == 0
				}, time.Second, 2*time.Millisecond)
			}
			peerResult := results(1, peer)
			arrival := at(admitted)
			require.Greater(t, arrival.Sub(begin), time.Duration(0))
			require.EqualValues(t, 2, f.activeHandlers.Load())
			active := f.assertFaultPeerSlots(t, true)
			close(allowPeer)
			other := <-peerResult
			require.NoError(t, other.err)
			require.True(t, other.first.After(arrival))
			resumedAt := time.Now()
			close(resume)
			main := <-mainResult
			require.NoError(t, main.err)
			var retryUS, backoffUS int64
			markers := []string{primary, peer}
			if mode == "http" {
				resumedAt = at(retryAt)
				require.GreaterOrEqual(t, resumedAt.Sub(begin), retry)
				retryUS = resumedAt.Sub(begin).Microseconds()
				require.EqualValues(t, 2, httpCalls.Load())
			} else {
				require.EqualValues(t, 3, dials.Load())
				require.EqualValues(t, 2, rejected.Load())
				// With the healthy peer gone, user 0 must still be isolated
				// from its socket and remain in backoff.
				marker := mode + "-fault-next"
				extra := f.faultPeerCall(ctx, 0, marker, false)
				require.NoError(t, extra.err)
				backoffUS = extra.elapsed.Microseconds()
				require.Positive(t, backoffUS)
				markers = append(markers, marker)
			}
			require.True(t, other.first.Before(resumedAt) && resumedAt.Before(main.first))
			require.Positive(t, other.elapsed.Microseconds())
			require.Positive(t, main.elapsed.Microseconds())
			f.drain(t)
			require.EqualValues(t, 1, peerCalls.Load())
			require.Equal(t, 3, upstream.requestCount())
			require.Empty(t, upstream.errorsSnapshot())
			for _, marker := range markers {
				records := upstream.requestsFor(marker)
				attempts := 1
				if marker == primary && mode == "http" {
					attempts = 2
				}
				require.Len(t, records, attempts)
				for _, r := range records {
					require.Equal(t, owner.Load(), r.accountID)
					require.Equal(t, mode != "http" && marker == peer, r.websocket)
					require.Equal(t, marker, gjson.GetBytes(r.body, "input.0.content.0.text").Str)
				}
				user := 0
				if marker == peer {
					user = 1
				}
				key := f.keys[user].ID
				f.expected[key]++
				matches := 0
				for _, row := range f.rows(t, key) {
					if (mode == "http" && row.upstreamID == "request_"+marker) || (mode != "http" && row.requestID == "resp_"+marker) {
						matches++
					}
				}
				require.Equal(t, 1, matches)
			}
			f.testLedgerAndSlots(t)
			released := f.assertFaultPeerSlots(t, false)
			t.Logf("fault_peer mode=%s handshakes=%d denials=%d active_account=%d final_account=%d peer_arrived_us=%d peer_output_us=%d resume_us=%d primary_output_us=%d peer_first_us=%d primary_first_us=%d retry_gap_us=%d backoff_first_us=%d",
				mode, dials.Load(), rejected.Load(), active, released, arrival.Sub(begin).Microseconds(), other.first.Sub(begin).Microseconds(),
				resumedAt.Sub(begin).Microseconds(), main.first.Sub(begin).Microseconds(), other.elapsed.Microseconds(), main.elapsed.Microseconds(), retryUS, backoffUS)
		})
	}
}
