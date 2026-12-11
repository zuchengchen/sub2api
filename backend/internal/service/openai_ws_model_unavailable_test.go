//go:build unit

package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestOpenAIWSModelUnavailablePassthroughStopsNextTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	upstream := newStagedPassthroughConn()
	account := passthroughLifecycleAccount()
	repo := newOpenAIModelUnavailableAccountRepo(account)
	svc := newPassthroughLifecycleService(passthroughLifecycleConfig(), upstream)
	svc.accountRepo = repo
	server, serverErr := startPassthroughLifecycleServer(t, ctx, svc, account)
	defer server.Close()
	client := dialPassthroughLifecycleClient(t, server)
	defer client.CloseNow()
	require.Equal(t, "response.create", gjson.GetBytes(requirePassthroughUpstreamWrite(t, upstream, time.Second), "type").String())

	upstream.Send(`{"type":"error","error":{"message":"The 'gpt-6-astra' model is not supported when using Codex with a ChatGPT account."}}`)
	upstream.Send(oauthReliabilityContractFailed(oauthReliabilityModelError, oauthReliabilityModelUsage))
	first, err := readPassthroughLifecycleFrame(t, client, 2*time.Second)
	require.NoError(t, err)
	require.Equal(t, OpenAIModelUnavailableClientMessage, gjson.GetBytes(first, "error.message").String())
	terminal, err := readPassthroughLifecycleFrame(t, client, 2*time.Second)
	require.NoError(t, err)
	require.Equal(t, OpenAIModelUnavailableClientMessage, gjson.GetBytes(terminal, "response.error.message").String())
	require.EqualValues(t, 11, gjson.GetBytes(terminal, "response.usage.input_tokens").Int())

	require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(`{"type":"response.create","model":"gpt-5.1","input":"next turn"}`)))
	select {
	case err := <-serverErr:
		require.Error(t, err)
	case <-ctx.Done():
		t.Fatal("relay did not stop before the next turn")
	}
	require.Empty(t, upstream.writes)
	require.Len(t, repo.attempts, 1)
	require.False(t, repo.accounts[0].IsSchedulable())
}

func TestOpenAIWSModelUnavailableRedirectedHandshakePreservesAccount(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/responses" {
			http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
			return
		}
		conn, err := coderws.Accept(w, r, nil)
		if err == nil {
			defer conn.CloseNow()
			_ = conn.Write(r.Context(), coderws.MessageText, []byte(oauthReliabilityContractFailed(oauthReliabilityModelError, "")))
		}
	}))
	defer server.Close()
	account := passthroughLifecycleAccount()
	header := http.Header{}
	header.Set("Authorization", "Bearer "+account.GetOpenAIProtocolAPIKey())
	dialer := newDefaultOpenAIWSClientDialer()
	conn, _, _, err := dialer.Dial(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http")+"/responses", header, "")
	require.NoError(t, err)
	defer conn.Close()
	event, err := conn.ReadMessage(t.Context())
	require.NoError(t, err)
	require.True(t, isOpenAIModelUnavailableTerminalEvent(event))
	repo := newOpenAIModelUnavailableAccountRepo(account)
	svc := &OpenAIGatewayService{accountRepo: repo}
	attempt := openAIWSModelAttemptForDial(account, account, header).verified(conn, nil)
	svc.disableOpenAIWSModelUnavailable(t.Context(), account, attempt)
	require.Empty(t, repo.attempts)
	require.True(t, repo.accounts[0].IsSchedulable())
}

func TestOpenAIWSModelUnavailableHTTPIngressSettlesBareCodexError(t *testing.T) {
	cfg := newOpenAIWSExecutionScopeTestConfig()
	cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
	conn := &openAIWSCaptureConn{events: [][]byte{
		[]byte(`{"type":"error","error":{"message":"The 'gpt-5.2' model is not supported when using Codex with a ChatGPT account."}}`),
	}}
	pool := newOpenAIWSConnPool(cfg)
	defer pool.Close()
	pool.setClientDialerForTest(&openAIWSCaptureDialer{conn: conn})
	account := newOpenAIOAuthNamespaceTestAccount()
	account.Extra["responses_websockets_v2_enabled"] = true
	account.Extra["openai_oauth_responses_websockets_v2_mode"] = OpenAIWSIngressModeCtxPool
	repo := newOpenAIModelUnavailableAccountRepo(account)
	httpUpstream := &httpUpstreamRecorder{}
	svc := &OpenAIGatewayService{cfg: cfg, accountRepo: repo, openaiWSPool: pool, httpUpstream: httpUpstream,
		toolCorrector: NewCodexToolCorrector(), tiboRouteDisabled: true}
	c, recorder := newOpenAIUpstreamErrorTestContext(t)
	_, err := svc.Forward(t.Context(), c, account, []byte(`{"model":"gpt-5.2","stream":false,"input":"hi"}`))
	require.Error(t, err)
	require.Equal(t, http.StatusBadRequest, c.Writer.Status())
	require.Equal(t, OpenAIModelUnavailableClientMessage, gjson.Get(recorder.Body.String(), "error.message").String())
	require.Len(t, repo.attempts, 1)
	require.False(t, repo.accounts[0].IsSchedulable())
	require.Empty(t, httpUpstream.requests)
}

func TestOpenAIWSModelUnavailableHTTPBridge(t *testing.T) {
	bare := `{"type":"error","error":{"message":"The 'gpt-6-astra' model is not supported when using Codex with a ChatGPT account."}}`
	for _, tc := range []struct {
		name    string
		resp    *http.Response
		disable bool
	}{
		{"HTTP provider model hint", newOpenAIRejectedFieldTestResponse(404, "unknown provider for model gpt-6-astra"), true},
		{"HTTP access denied", newOpenAIRejectedFieldTestResponse(403, `{"error":{"code":"model_access_denied","param":"model"}}`), true},
		{"SSE bare then EOF", oauthReliabilityContractSSE(bare), true},
		{"SSE paired rejection", oauthReliabilityContractSSE(bare, oauthReliabilityContractFailed(oauthReliabilityModelError, oauthReliabilityModelUsage)), true},
		{"SSE superseded bare error", oauthReliabilityContractSSE(bare, `{"type":"response.completed","response":{"id":"resp_ok","status":"completed","output":[]}}`), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := newOpenAIOAuthNamespaceTestAccount()
			repo := newOpenAIModelUnavailableAccountRepo(account)
			upstream := &openAIRecoveryUpstream{do: func(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
				tc.resp.Request = req
				return tc.resp, nil
			}}
			svc := &OpenAIGatewayService{cfg: &config.Config{}, accountRepo: repo, httpUpstream: upstream}
			c, _ := newOpenAIUpstreamErrorTestContext(t)
			payload := []byte(`{"type":"response.create","model":"gpt-6-astra","instructions":"test","input":"hi"}`)
			var frames []string
			_, err := svc.proxyOpenAIWSHTTPBridgeTurn(t.Context(), c, account, account.GetOpenAIAccessToken(), payload, len(payload), "gpt-6-astra", "", "", "", "", 1, func(b []byte) error {
				frames = append(frames, string(b))
				return nil
			})
			wire := strings.Join(frames, "\n")
			if tc.disable {
				require.Error(t, err)
				require.Contains(t, wire, OpenAIModelUnavailableClientMessage)
				require.Len(t, repo.attempts, 1)
				require.Equal(t, AccountStatusInactive, repo.accounts[0].Status)
				require.False(t, repo.accounts[0].Schedulable)
			} else {
				require.NoError(t, err)
				require.NotContains(t, wire, OpenAIModelUnavailableClientMessage)
				require.Empty(t, repo.attempts)
				require.True(t, repo.accounts[0].IsSchedulable())
			}
		})
	}
}
