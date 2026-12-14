package service

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestGolden_CodexResponseExclusionsTransport(t *testing.T) {
	svc := &OpenAIGatewayService{}
	account := &Account{ID: 772, Type: AccountTypeOAuth, Platform: PlatformOpenAI, Credentials: map[string]any{"chatgpt_account_id": "fixture"}}
	decision := OpenAIWSProtocolDecision{Transport: OpenAIUpstreamTransportResponsesWebsocketV2}
	for _, tc := range []struct {
		name            string
		stream, exclude []string
	}{
		{"absent", nil, nil},
		{"default", []string{"delta.sequence_number,reasoning.added.encrypted_content"}, []string{"tools,usage.attribution"}},
		{"opt_out", []string{""}, []string{"tools"}},
		{"custom", []string{"delta.sequence_number", "reasoning.added.encrypted_content"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			body := []byte(`{"model":"gpt-6.3-astra","stream":true,"input":[{"role":"user","content":"fixture"}]}`)
			makeContext := func() *gin.Context {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
				c.Set("api_key", &APIKey{ID: 2})
				for _, v := range tc.stream {
					c.Request.Header.Add(codexExcludeStreamFields, v)
				}
				for _, v := range tc.exclude {
					c.Request.Header.Add(codexExcludeResponse, v)
				}
				return c
			}
			check := func(h http.Header) {
				require.Equal(t, tc.stream, h.Values(codexExcludeStreamFields))
				require.Equal(t, tc.exclude, h.Values(codexExcludeResponse))
			}
			upstream, err := svc.buildUpstreamRequest(ctx, makeContext(), account, body, "fixture-token", true, "", true)
			require.NoError(t, err)
			check(upstream.Header)
			pass, err := svc.buildUpstreamRequestOpenAIPassthrough(ctx, makeContext(), account, body, "fixture-token")
			require.NoError(t, err)
			check(pass.Header)
			websocket, _, err := svc.buildOpenAIWSHeaders(ctx, makeContext(), account, "fixture-token", decision, true, "", "", "", "gpt-6.3-astra", "")
			require.NoError(t, err)
			check(websocket)
			for _, other := range []*Account{{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}, {Platform: PlatformOpenAI, Type: AccountTypeSetupToken}, {Platform: PlatformAnthropic, Type: AccountTypeOAuth}} {
				h := make(http.Header)
				copyCodexResponseExclusions(makeContext(), other, h)
				require.Empty(t, h)
			}
			bridge := makeContext()
			bridge.Set(openAICompatMessagesBridgeContextKey, true)
			h := make(http.Header)
			copyCodexResponseExclusions(bridge, account, h)
			require.Empty(t, h)
		})
	}
}

func TestGolden_CodexResponseExclusionsPoolReuse(t *testing.T) {
	cfg := &config.Config{}
	cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 5
	cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 5
	pool := newOpenAIWSConnPool(cfg)
	t.Cleanup(pool.Close)
	pool.setClientDialerForTest(&openAIWSCountingDialer{})
	account := &Account{ID: 773, Platform: PlatformOpenAI, Type: AccountTypeOAuth}
	acquire := func(h http.Header) string {
		lease, err := pool.Acquire(context.Background(), openAIWSAcquireRequest{Account: account, WSURL: "wss://example.com/v1/responses", Headers: h})
		require.NoError(t, err)
		defer lease.Release()
		return lease.ConnID()
	}
	seen := make(map[string]bool)
	for _, h := range []http.Header{
		{},
		{"X-Codex-Exclude-Stream-Fields": {""}},
		{"X-Codex-Exclude-Stream-Fields": {"delta.sequence_number"}},
		{"X-Codex-Exclude": {"tools"}},
		{"X-Codex-Exclude": {"tools,usage.attribution"}},
	} {
		id := acquire(h)
		require.False(t, seen[id], "must not reuse a socket with different negotiated exclusions")
		seen[id] = true
		require.Equal(t, id, acquire(h.Clone()))
	}
}

func TestGolden_CodexResponseExclusionsPreserveRequiredFields(t *testing.T) {
	account := &Account{Type: AccountTypeOAuth, Platform: PlatformOpenAI}
	for _, bad := range []string{"usage", "tools, usage", "output", "function_call_output", "usage.attribution,*", "tools,", "delta.sequence_number"} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		c.Request.Header.Add(codexExcludeResponse, "tools")
		c.Request.Header.Add(codexExcludeResponse, bad)
		c.Request.Header.Add(codexExcludeStreamFields, "delta.sequence_number,usage.attribution")
		h := make(http.Header)
		copyCodexResponseExclusions(c, account, h)
		require.Empty(t, h)
	}
}
