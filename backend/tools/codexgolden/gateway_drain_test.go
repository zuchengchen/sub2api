//go:build linux

package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/synctest"

	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
)

func TestGatewayDrainAfterCLIExit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		worker  *rustProcess
		witness *rustTunnelWitness
		cancel  bool
	}{
		{"go", nil, &rustTunnelWitness{}, false},
		{"go_cancel", nil, &rustTunnelWitness{}, true},
		{"rust", &rustProcess{}, nil, false},
		{"rust_cancel", &rustProcess{}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var handlers sync.WaitGroup
				disconnected, release := make(chan struct{}), make(chan struct{})
				finish := sync.OnceFunc(func() { close(release) })
				defer finish()
				observed := 0
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					handlers.Add(1)
					defer handlers.Done()
					conn, err := coderws.Accept(w, r, nil)
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.CloseNow()
					if _, _, err = conn.Read(r.Context()); err == nil {
						t.Error("unexpected client message")
					}
					close(disconnected)
					<-release
					observed++
				}))
				cli, _, err := coderws.Dial(ctx, "ws://example.com/", &coderws.DialOptions{HTTPClient: server.Client()})
				require.NoError(t, err)
				require.NoError(t, cli.CloseNow())
				<-disconnected

				closed, result := make(chan struct{}), make(chan error, 1)
				go func() {
					result <- drainRecordedGateway(ctx, func() {
						server.Close()
						close(closed)
					}, &handlers, tc.worker, tc.witness)
				}()
				synctest.Wait()
				select {
				case <-closed:
				default:
					t.Fatal("server did not stop accepting requests")
				}
				require.Empty(t, result, "returned before the deferred observation")
				if tc.cancel {
					cancel()
					synctest.Wait()
					require.Len(t, result, 1)
					require.ErrorIs(t, <-result, context.Canceled)
					finish()
					handlers.Wait()
				} else {
					finish()
					require.NoError(t, <-result)
				}
				require.Equal(t, 1, observed)
			})
		})
	}
}

func TestGatewayDrainKeepsHistoricalGoReplay(t *testing.T) {
	require.NoError(t, drainRecordedGateway(t.Context(), func() { t.Error("unexpected close") }, &sync.WaitGroup{}, nil, nil))
}
