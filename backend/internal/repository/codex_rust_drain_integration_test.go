//go:build rustintegration && linux

package repository

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	pkghttputil "github.com/Wei-Shaw/sub2api/internal/pkg/httputil"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

// The Rust request has a separate attempt lifetime. A detached client can
// still receive final usage after disconnect, but heartbeats and a blocked
// header read must never hold the worker indefinitely.
func TestRustRepositoryAuxiliaryBillingDrain(t *testing.T) {
	const preamble = ": begin\n\n"
	const terminal = "data: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"output_tokens\":7}}}\n\n"
	for _, mode := range []string{"late-usage-gzip", "continuous-pings", "pending-headers", "header-timeout", "caller-cancel", "early-close"} {
		t.Run(mode, func(t *testing.T) {
			client, cancelClient := context.WithCancel(t.Context())
			defer cancelClient()
			cfg := &config.Config{}
			cfg.Gateway.StreamDataIntervalTimeout = 1
			cfg.Gateway.OpenAIResponseHeaderTimeout = 30
			if mode == "header-timeout" {
				cfg.Gateway.OpenAIResponseHeaderTimeout = 1
			}
			var calls atomic.Int32
			upstreamDone := make(chan struct{})
			server, ca := auxRustTestServer(t, func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil || string(body) != "{}" || r.URL.Path != auxProbe || r.Method != "POST" || r.TLS == nil || calls.Add(1) != 1 {
					t.Error("unexpected Rust HTTP drain request")
					w.WriteHeader(400)
					return
				}
				defer close(upstreamDone)
				deadline := time.After(auxRustDeadline)
				if mode == "pending-headers" || mode == "header-timeout" {
					if mode == "pending-headers" {
						cancelClient()
					}
					select {
					case <-r.Context().Done():
					case <-deadline:
						t.Error("blocking header wait outlived the attempt")
					}
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				var writer io.Writer = w
				var compressor *gzip.Writer
				if mode == "late-usage-gzip" {
					w.Header().Set("Content-Encoding", "gzip")
					compressor = gzip.NewWriter(w)
					writer = compressor
				}
				_, _ = io.WriteString(writer, preamble)
				if compressor != nil {
					_ = compressor.Flush()
				}
				_ = http.NewResponseController(w).Flush()
				if compressor != nil {
					select {
					case <-client.Done():
						_, _ = io.WriteString(writer, terminal)
						_ = compressor.Close()
					case <-r.Context().Done():
						t.Error("late usage was canceled prematurely")
					case <-deadline:
						t.Error("first event did not reach the client")
					}
					return
				}
				var pings <-chan time.Time
				if mode == "continuous-pings" {
					ticker := time.NewTicker(10 * time.Millisecond)
					defer ticker.Stop()
					pings = ticker.C
				}
				for {
					select {
					case <-pings:
						_, _ = io.WriteString(w, ": ping\n\n")
						_ = http.NewResponseController(w).Flush()
					case <-r.Context().Done():
						return
					case <-deadline:
						t.Error("Rust HTTP body outlived the attempt")
						return
					}
				}
			})
			startAuxRustWorker(t, ca)
			before := codextransport.Snapshot(t.Context())
			require.True(t, before.Healthy)
			ctx := client
			if mode != "caller-cancel" {
				ctx = pkghttputil.DetachUpstreamContext(client)
			}
			ctx = service.WithHTTPUpstreamProfile(ctx, service.HTTPUpstreamProfileOpenAI)
			req, err := http.NewRequestWithContext(ctx, "POST", server.URL+auxProbe, strings.NewReader("{}"))
			require.NoError(t, err)
			req.Header.Set("Session-Id", "drain-"+mode)
			d := codextransport.Plan(11, req.Header, false)
			require.True(t, d.Rust)
			upstream := &httpUpstreamService{cfg: cfg}
			resp, err := upstream.doRustCodexHTTP(req, "", d, true)
			switch mode {
			case "pending-headers", "header-timeout":
				require.Nil(t, resp)
				require.True(t, codextransport.IsTransportError(err))
				if mode == "pending-headers" {
					require.ErrorIs(t, err, context.Canceled)
				} else {
					require.NoError(t, client.Err())
					require.NotErrorIs(t, err, context.Canceled)
				}
				require.False(t, d.Fallback(ctx, err, true))
			default:
				require.NoError(t, err)
				defer resp.Body.Close()
				require.True(t, codextransport.IsResponse(resp))
				first := make([]byte, len(preamble))
				_, err = io.ReadFull(resp.Body, first)
				require.NoError(t, err)
				require.Equal(t, preamble, string(first))
				if mode == "early-close" {
					require.NoError(t, resp.Body.Close())
					require.NoError(t, client.Err())
				} else {
					cancelClient()
					data, err := io.ReadAll(resp.Body)
					if mode == "late-usage-gzip" {
						require.NoError(t, err)
						require.Equal(t, terminal, string(data))
					} else {
						require.ErrorIs(t, err, context.Canceled)
						require.True(t, codextransport.IsTransportError(err))
						if mode == "continuous-pings" {
							require.Contains(t, string(data), ": ping")
						}
					}
				}
				require.NoError(t, resp.Body.Close())
				if mode != "caller-cancel" {
					require.NoError(t, resp.Request.Context().Err())
				}
			}
			if mode != "caller-cancel" {
				require.NoError(t, req.Context().Err())
			}
			select {
			case <-upstreamDone:
			case <-time.After(auxRustDeadline):
				t.Fatal("Rust did not release upstream")
			}
			after := codextransport.Snapshot(t.Context())
			require.True(t, after.Healthy)
			require.Equal(t, int32(1), calls.Load())
			require.Equal(t, before.HTTP.RustAttempts+1, after.HTTP.RustAttempts)
			require.Equal(t, before.HTTP.GoAttempts, after.HTTP.GoAttempts)
			require.Equal(t, before.Fallback, after.Fallback)
			require.Equal(t, before.InFlight, after.InFlight)
		})
	}
}
