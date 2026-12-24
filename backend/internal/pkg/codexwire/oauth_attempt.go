package codexwire

import (
	"context"
	"errors"
	"sync/atomic"
)

type oauthAttemptKey struct{}

// WithOAuthAttempt protects one non-repeatable OAuth grant across a
// connection retry, ALPN fallback, and the caller's response decoding.
func WithOAuthAttempt(ctx context.Context, flag *atomic.Bool) context.Context {
	return WithSingleWriteAttempt(ctx, flag)
}

// WithSingleWriteAttempt marks the first application write on a dedicated
// H1 or H2 exchange. Pre-write dial failures leave the marker unset.
func WithSingleWriteAttempt(ctx context.Context, flag *atomic.Bool) context.Context {
	return context.WithValue(ctx, oauthAttemptKey{}, flag)
}

func oauthAttempt(ctx context.Context) *atomic.Bool {
	if ctx == nil {
		return nil
	}
	flag, _ := ctx.Value(oauthAttemptKey{}).(*atomic.Bool)
	return flag
}

// Mark the first application write, never CONNECT, TLS, or the H2 preface.
// Even a failed Write may have handed bytes to the peer.
func beginOAuthWrite(ctx context.Context) error {
	flag := oauthAttempt(ctx)
	if flag == nil {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !flag.CompareAndSwap(false, true) {
		return errors.New("codexwire: OAuth submission already attempted")
	}
	return nil
}
