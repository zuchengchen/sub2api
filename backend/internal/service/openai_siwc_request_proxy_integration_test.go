//go:build unit && bps_request_integration

package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/mihomo"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type siwcRequestProxyGrantRepo struct {
	*reauthTestRepo
	OpenAISIWCOAuthRepository
	ciphertext string
}

func (r *siwcRequestProxyGrantRepo) GetSIWCCredentials(context.Context, int64) (string, error) {
	return r.ciphertext, nil
}

type siwcLocalHTTPUpstream struct {
	HTTPUpstream
	do func(*http.Request, string, int64) (*http.Response, error)
}

func (u siwcLocalHTTPUpstream) Do(req *http.Request, proxy string, accountID int64, _ int) (*http.Response, error) {
	return u.do(req, proxy, accountID)
}

func TestSIWCRequestProxyBindsGatewayAndAccountTestToSelectedExit(t *testing.T) {
	restore := mihomo.InstallBPSRequestIntegrationProbe(func(context.Context, string) error { return nil })
	t.Cleanup(restore)
	type observedRequest struct {
		host, path, bearer, cookie string
	}
	observed := make(chan observedRequest, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		observed <- observedRequest{r.URL.Host, r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Cookie")}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, siwcStreamDelta+siwcStreamCompleted)
	}))
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	require.NoError(t, err)
	port, err := strconv.Atoi(u.Port())
	require.NoError(t, err)
	proxy := &Proxy{ID: 19, Protocol: "http", Host: u.Hostname(), Port: port, Status: StatusActive}
	httpTransport := &http.Transport{Proxy: http.ProxyURL(u)}
	t.Cleanup(httpTransport.CloseIdleConnections)
	client := &http.Client{Transport: httpTransport, Timeout: 2 * time.Second}

	reauth, reader, repo, _, _, _ := newReauthTestService("acct-1")
	t.Cleanup(reauth.oauth.Stop)
	reader.proxy = proxy
	account := reader.account
	account.Concurrency = 3
	account.Extra = map[string]any{
		OpenAISIWCEnabledKey: true,
		OpenAIProxyModeKey:   OpenAIProxyModeRequest,
		OpenAIProxyIDsKey:    []int64{proxy.ID},
	}
	raw, err := json.Marshal(siwcGrant{
		AccessToken: "synthetic-siwc", RefreshToken: "synthetic-refresh", ClientID: "fixture-client",
		Subject: "fixture-subject", Workspace: "acct-1", Email: "user@example.com",
		Scope: openai.SIWCDirectScope, ExpiresAt: time.Now().Add(time.Hour).Unix(),
	})
	require.NoError(t, err)
	ciphertext, err := reauth.encryptor.Encrypt(string(raw))
	require.NoError(t, err)
	reauth.repo = &siwcRequestProxyGrantRepo{reauthTestRepo: repo, ciphertext: ciphertext}
	mihomo.SetBPSStaticProxyRecords([]mihomo.BPSStaticProxy{{ID: proxy.ID, URL: proxy.URL()}})
	mihomo.SetBPSStaticRequestGroups(map[int64][]int64{account.ID: {proxy.ID}})
	mihomo.WarmBPSPools(t.Context(), 0, 1)

	gateway := openAIClientToolsTestService(nil)
	gateway.SetOpenAIAuthConnections(reauth)
	gateway.SetOpenAISIWCGatewayCredentials(reauth)
	var sent *http.Request
	var sends int
	gateway.httpUpstream = siwcLocalHTTPUpstream{do: func(req *http.Request, proxyURL string, accountID int64) (*http.Response, error) {
		sends++
		sent = req
		require.Equal(t, proxy.URL(), proxyURL)
		require.Equal(t, account.ID, accountID)
		require.Equal(t, openaiSIWCEndpoint, req.URL.String())
		require.True(t, HTTPUpstreamRedirectsDisabled(req.Context()))
		bound, err := ValidateOpenAIRequestProxyEgress(req.Context(), accountID, proxyURL)
		require.NoError(t, err)
		require.True(t, bound)
		// A loopback proxy is the only transport. Use HTTP for the fixture
		// so it can answer without TLS interception or an external connection.
		local := req.Clone(req.Context())
		local.URL.Scheme = "http"
		return client.Do(local)
	}}
	accountTest := &AccountTestService{
		accountRepo: &mockAccountRepoForTest{accountsByID: map[int64]*Account{account.ID: account}},
	}
	accountTest.SetOpenAIGatewayService(gateway)
	for _, tc := range []struct {
		path, body, terminal string
	}{
		{"/v1/responses", `{"model":"gpt-5.4","input":"hi","stream":true}`, "response.completed"},
		{"/v1/chat/completions", `{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}],"stream":true}`, "[DONE]"},
		{"/v1/messages", `{"model":"gpt-5.4","messages":[{"role":"user","content":"hi"}],"max_tokens":16,"stream":true}`, "message_stop"},
		{"/api/v1/admin/accounts/42/test", "", `"type":"test_complete","success":true`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)).WithContext(t.Context())
			c.Request.Header.Set("Cookie", "synthetic-codex-cookie")
			switch tc.path {
			case "/v1/responses":
				_, err = gateway.Forward(t.Context(), c, account, []byte(tc.body))
			case "/v1/chat/completions":
				_, err = gateway.ForwardAsChatCompletions(t.Context(), c, account, []byte(tc.body), "", "")
			case "/v1/messages":
				_, err = gateway.ForwardAsAnthropic(t.Context(), c, account, []byte(tc.body), "", "")
			default:
				err = accountTest.TestAccountConnection(c, account.ID, "gpt-5.4", "hi", "")
			}
			require.NoError(t, err)
			require.Equal(t, http.StatusOK, w.Code)
			require.Contains(t, w.Body.String(), tc.terminal)
			require.Len(t, observed, 1)
			require.Equal(t, observedRequest{"api.openai.com", "/v1/responses", "Bearer synthetic-siwc", ""}, <-observed)
			bound, validationErr := ValidateOpenAIRequestProxyEgress(sent.Context(), account.ID, proxy.URL())
			require.True(t, bound)
			require.Error(t, validationErr, "finished responses release their proxy lease")
		})
	}
	require.Equal(t, 4, sends)
	require.Equal(t, "old-access", account.GetCredential("access_token"))

	mihomo.SetBPSStaticProxyRecords(nil)
	body := []byte(`{"model":"gpt-5.4","input":"hi","stream":true}`)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(body)))
	_, err = gateway.Forward(t.Context(), c, account, body)
	require.Error(t, err)
	require.Equal(t, http.StatusServiceUnavailable, w.Code)
	require.Contains(t, w.Body.String(), "openai_proxy_unavailable")
	require.Equal(t, 4, sends, "missing approved proxy must prevent egress")
}
