//go:build unit

package service

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

type codexGrantClient struct {
	OpenAIOAuthClient
	calls   atomic.Int32
	started chan struct{}
	release chan struct{}
}

var errSyntheticGrantRejected = errors.New("synthetic token rejected")

func (c *codexGrantClient) issue(ctx context.Context) (*openai.TokenResponse, error) {
	if c.calls.Add(1) != 1 {
		return nil, errSyntheticGrantRejected
	}
	close(c.started)
	select {
	case <-c.release:
		return nil, ErrCodexOAuthDeliveryUnknown
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *codexGrantClient) ExchangeCode(ctx context.Context, code, verifier, redirect, proxy, clientID string) (*openai.TokenResponse, error) {
	return c.issue(ctx)
}

func (c *codexGrantClient) RefreshTokenWithClientID(ctx context.Context, token, proxy, clientID string) (*openai.TokenResponse, error) {
	return c.issue(ctx)
}

func TestCodex1773GrantConsumption(t *testing.T) {
	for _, login := range []bool{true, false} {
		name := "refresh"
		if login {
			name = "authorization"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			client := &codexGrantClient{started: make(chan struct{}), release: make(chan struct{})}
			unblock := sync.OnceFunc(func() { close(client.release) })
			defer unblock()
			svc := NewOpenAIOAuthService(nil, client)
			defer svc.Stop()
			account := &Account{ID: 928, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
			bound := WithCodexAuxiliaryAccount(ctx, account)
			importCtx := WithCodexRefreshImport(ctx, openai.ClientID)
			attempt := func(ctx context.Context, grant string) error {
				if login {
					_, err := svc.ExchangeCode(ctx, &OpenAIExchangeCodeInput{SessionID: grant, Code: "synthetic", State: "valid"})
					return err
				}
				_, err := svc.RefreshTokenWithClientID(ctx, grant, "", openai.ClientID)
				return err
			}
			for _, grant := range []string{"first", "replacement"} {
				svc.sessionStore.Set(grant, &openai.OAuthSession{State: "valid", ClientID: openai.ClientID, CreatedAt: time.Now()})
			}
			if login {
				_, err := svc.ExchangeCode(ctx, &OpenAIExchangeCodeInput{SessionID: "first", Code: "synthetic", State: "invalid"})
				require.Error(t, err)
				_, ok := svc.sessionStore.Get("first")
				require.True(t, ok)
				require.Zero(t, client.calls.Load())
			}
			done := make(chan error, 1)
			go func() { done <- attempt(bound, "first") }()
			select {
			case <-client.started:
			case <-ctx.Done():
				t.Fatal("first grant did not reach the token client")
			}
			require.Error(t, attempt(importCtx, "first"), "the same grant is in flight")
			require.EqualValues(t, 1, client.calls.Load())
			unblock()
			require.ErrorIs(t, <-done, ErrCodexOAuthDeliveryUnknown)
			require.Error(t, attempt(bound, "first"), "an account-lock waiter may still read the old credential")
			require.Error(t, attempt(importCtx, "first"), "an unbound import must not replay it either")
			require.EqualValues(t, 1, client.calls.Load())
			require.ErrorIs(t, attempt(bound, "replacement"), errSyntheticGrantRejected)
			require.ErrorIs(t, attempt(bound, "replacement"), errSyntheticGrantRejected, "a known rejection follows existing retry policy")
			require.EqualValues(t, 3, client.calls.Load())
		})
	}
}
