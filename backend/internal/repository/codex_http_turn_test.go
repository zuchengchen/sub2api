//go:build unit

package repository

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCodexTurnReleaseAtExactReadOffset(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  int64
		want int
	}{{"exact", 3, 1}, {"prefetched", 2, 0}, {"incomplete", 4, 0}, {"unconfirmed", 0, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			count := 0
			b := &cancelOnCloseBody{ReadCloser: io.NopCloser(strings.NewReader("abc")), cancel: cancel,
				confirmTurn: func() { require.NoError(t, ctx.Err()); count++ }}
			raw, err := io.ReadAll(b)
			require.NoError(t, err)
			require.Equal(t, "abc", string(raw))
			b.turnEnd.Store(tc.end)
			require.NoError(t, b.Close())
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.NoError(t, b.Close())
			require.Equal(t, tc.want, count)
			_, err = b.Read(make([]byte, 1))
			require.ErrorIs(t, err, http.ErrBodyReadAfterClose)
		})
	}
}

type codexTurnPendingRead struct {
	ctx     context.Context
	started chan struct{}
}

func (p *codexTurnPendingRead) Read([]byte) (int, error) {
	close(p.started)
	<-p.ctx.Done()
	return 0, p.ctx.Err()
}
func (p *codexTurnPendingRead) Close() error { return nil }

func TestCodexTurnCloseCancelsConcurrentRead(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r := &codexTurnPendingRead{ctx, make(chan struct{})}
	b := &cancelOnCloseBody{ReadCloser: r, cancel: cancel, turnRead: 3, confirmTurn: func() { t.Error("returned busy connection") }}
	done := make(chan error, 1)
	go func() { _, err := b.Read(make([]byte, 1)); done <- err }()
	<-r.started
	b.turnEnd.Store(3)
	require.NoError(t, b.Close())
	require.ErrorIs(t, <-done, context.Canceled)
	require.NoError(t, b.Close())
}
