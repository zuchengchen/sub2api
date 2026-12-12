package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type liveHTTPUpstreamStub struct {
	request *http.Request
	body    []byte
}

type liveAttestationStub struct {
	header string
	err    error
}

func (s liveAttestationStub) Check(context.Context) error {
	return s.err
}

func (s liveAttestationStub) Generate(context.Context) (string, error) {
	return s.header, s.err
}

func (s *liveHTTPUpstreamStub) Do(
	request *http.Request,
	_ string,
	_ int64,
	_ int,
) (*http.Response, error) {
	s.request = request
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}
	s.body = body
	return &http.Response{
		StatusCode: http.StatusOK,
		Header: http.Header{
			"Location": {"/backend-api/codex/call_test"},
		},
		Body: io.NopCloser(strings.NewReader("v=0\r\n")),
	}, nil
}

func (s *liveHTTPUpstreamStub) DoWithTLS(
	request *http.Request,
	proxyURL string,
	accountID int64,
	accountConcurrency int,
	_ *tlsfingerprint.Profile,
) (*http.Response, error) {
	return s.Do(request, proxyURL, accountID, accountConcurrency)
}

func TestLiveCapabilityOnlyAllowsOpenAIOAuth(t *testing.T) {
	require.True(t, (&Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}).SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityLive))
	require.False(t, (&Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}).SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityLive))
	require.False(t, (&Account{Platform: PlatformGrok, Type: AccountTypeOAuth}).SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityLive))
	require.False(t, (&Account{
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			openAIAuthModeCredentialKey: OpenAIAuthModePersonalAccessToken,
		},
	}).SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityLive))
	require.False(t, (&Account{
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Credentials: map[string]any{
			openAIAuthModeCredentialKey: OpenAIAuthModeAgentIdentity,
		},
	}).SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityLive))
}

func TestValidateLiveCallRequestDoesNotRequireDelegation(t *testing.T) {
	request := &LiveCallRequest{
		SDP:     "v=0\r\n",
		Session: json.RawMessage(`{"model":"gpt-live-test","instructions":"hello"}`),
	}
	require.NoError(t, ValidateLiveCallRequest(request))
	require.NotContains(t, string(request.Session), "delegation")
}

func TestCreateUpstreamLiveCallPreservesSession(t *testing.T) {
	upstream := &liveHTTPUpstreamStub{}
	service := &OpenAIGatewayService{
		cfg:          &config.Config{},
		httpUpstream: upstream,
	}
	account := &Account{
		ID:          7,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeOAuth,
		Concurrency: 2,
		Credentials: map[string]any{
			"access_token":       "test-access-token",
			"chatgpt_account_id": "acct_test",
		},
	}
	session := json.RawMessage(`{
		"model":"gpt-live-test",
		"delegation":{"type":"client"},
		"custom":{"keep":true}
	}`)

	created, err := service.createUpstreamLiveCall(context.Background(), account, &LiveCallRequest{
		SDP:     "v=offer\r\n",
		Session: session,
	}, `{"v":1,"s":0,"t":"v1.test"}`)
	require.NoError(t, err)
	require.Equal(t, "call_test", created.CallID)
	require.Equal(t, []byte("v=0\r\n"), created.SDP)

	var forwarded struct {
		SDP     string          `json:"sdp"`
		Session json.RawMessage `json:"session"`
	}
	require.NoError(t, json.Unmarshal(upstream.body, &forwarded))
	require.Equal(t, "v=offer\r\n", forwarded.SDP)
	require.JSONEq(t, string(session), string(forwarded.Session))
	require.Equal(t, "Bearer test-access-token", upstream.request.Header.Get("Authorization"))
	require.Equal(t, "acct_test", upstream.request.Header.Get("Chatgpt-Account-Id"))
	require.Equal(t, "quicksilver=v2", upstream.request.Header.Get("OpenAI-Alpha"))
	require.Equal(t, `{"v":1,"s":0,"t":"v1.test"}`, upstream.request.Header.Get(liveAttestationHeader))
	require.NotEmpty(t, upstream.request.Header.Get("Session-Id"))
	require.NotEmpty(t, upstream.request.Header.Get("Thread-Id"))
	require.Equal(t, upstream.request.Header.Get("Session-Id"), upstream.request.Header.Get("Thread-Id"))
	require.Empty(t, upstream.request.Header.Get("x-codex-turn-metadata"), "standalone Live has no saved thread source")
	require.Empty(t, upstream.request.Header.Get("OpenAI-Beta"))
	require.Equal(t, HTTPUpstreamProfileOpenAI, HTTPUpstreamProfileFromContext(upstream.request.Context()))
	require.True(t, HTTPUpstreamRedirectsDisabled(upstream.request.Context()))
}

func TestCreateLiveCallRoutesLegacyAstraAndKeepsRequestedModel(t *testing.T) {
	t.Cleanup(resetOpenAIAdvancedSchedulerSettingCacheForTest)
	for _, tc := range []struct{ name, requested, session string }{
		{"astra", "gpt-6-astra", "gpt-6-astra"},
		{"astra_6_2", "gpt-6.2-astra", "gpt-6.2-astra"},
		{"composite", "gpt-6.2-astra", "gpt-6.3-astra"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _ := liveTransportTestService(t, false)
			account := svc.accountRepo.(*liveTestAccountRepo).account
			store := &liveRouteStore{liveTestStore: &liveTestStore{}, observerDone: make(chan struct{})}
			upstream := &liveHTTPUpstreamStub{}
			svc.cache = store
			svc.httpUpstream = upstream
			svc.openaiScheduler = &liveRouteScheduler{account: account}
			svc.rateLimitService = newOpenAIAdvancedSchedulerRateLimitService("true")
			svc.concurrencyService = NewConcurrencyService(&liveTestConcurrencyCache{})
			svc.liveAttestation = liveAttestationStub{header: "test-attestation"}
			request := &LiveCallRequest{
				SDP:     "v=offer",
				Session: json.RawMessage(`{"model":"` + tc.session + `","instructions":"say gpt-6-astra","metadata":{"model":"gpt-6.2-astra"}}`),
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if tc.session != tc.requested {
				ctx = WithCompositeRouteDecision(ctx, CompositeRouteDecision{
					Matched: true, PublicModel: tc.requested, UpstreamModel: tc.session, TargetPlatform: PlatformOpenAI,
				})
			}
			created, err := svc.CreateLiveCall(ctx, request, LiveCallIdentity{UserID: 12, APIKeyID: 13}, 1)
			require.NoError(t, err)
			require.Equal(t, "gpt-6.3-astra", gjson.GetBytes(upstream.body, "session.model").String())
			require.Equal(t, "say gpt-6-astra", gjson.GetBytes(upstream.body, "session.instructions").String())
			require.Equal(t, "gpt-6.2-astra", gjson.GetBytes(upstream.body, "session.metadata.model").String())
			select {
			case <-store.observerDone:
			case <-ctx.Done():
				t.Fatal("timed out waiting for Live observer")
			}
			record, err := store.GetLiveCall(ctx, hashLiveCallID(created.CallID))
			require.NoError(t, err)
			require.Equal(t, tc.requested, record.Model)
			require.Equal(t, tc.session, gjson.GetBytes(request.Session, "model").String())
		})
	}
}

func TestLiveAttestationCipherRoundTripAndRejectsOtherInstanceKey(t *testing.T) {
	first := newLiveAttestationCipher(&config.Config{
		JWT: config.JWTConfig{Secret: "first-live-secret"},
	})
	second := newLiveAttestationCipher(&config.Config{
		JWT: config.JWTConfig{Secret: "second-live-secret"},
	})
	require.NotNil(t, first)
	require.NotNil(t, second)

	ciphertext, err := first.Encrypt(`{"v":1,"s":0,"t":"v1.opaque"}`)
	require.NoError(t, err)
	require.NotContains(t, ciphertext, "opaque")

	plaintext, err := first.Decrypt(ciphertext)
	require.NoError(t, err)
	require.Equal(t, `{"v":1,"s":0,"t":"v1.opaque"}`, plaintext)

	_, err = second.Decrypt(ciphertext)
	require.Error(t, err)
}

func TestLiveSidebandReusesCreationContext(t *testing.T) {
	upstream := &liveHTTPUpstreamStub{}
	svc := &OpenAIGatewayService{
		cfg: &config.Config{}, httpUpstream: upstream,
		liveAttestationCipher: newLiveAttestationCipher(&config.Config{JWT: config.JWTConfig{Secret: "live-snapshot-test"}}),
	}
	account := directImagesTestAccount()
	account.Extra = map[string]any{codexClientFamilyExtraKey: codexClientFamilyExec}
	created, err := svc.createUpstreamLiveCall(context.Background(), account, &LiveCallRequest{SDP: "v=offer\r\n", Session: json.RawMessage(`{"model":"gpt-live-test"}`)}, "test-attestation")
	require.NoError(t, err)
	record := &LiveCallRecord{AccountID: account.ID, CallID: created.CallID}
	record.AttestationCiphertext, err = svc.liveAttestationCipher.Encrypt("test-attestation")
	require.NoError(t, err)
	record.UpstreamContextCiphertext, err = svc.encryptLiveUpstreamContext(account.ID, created.CallID, created.upstreamHeaders)
	require.NoError(t, err)
	require.NotContains(t, record.UpstreamContextCiphertext, "test-token")
	account.Credentials["access_token"] = "changed-after-creation"
	account.Extra[codexClientFamilyExtraKey] = codexClientFamilyTUI
	for range 2 {
		headers, err := svc.liveSidebandHeaders(context.Background(), account, record)
		require.NoError(t, err)
		for _, key := range []string{"Authorization", "Chatgpt-Account-Id", "User-Agent", "Originator", "Version", "session-id", "thread-id", "OpenAI-Alpha", openAIWSTurnMetadataHeader, liveAttestationHeader} {
			require.Equal(t, upstream.request.Header.Get(key), headers.Get(key), key)
		}
		require.Empty(t, headers.Get("Content-Type"))
		require.Empty(t, headers.Get("Accept"))
	}
	otherCall := *record
	otherCall.CallID = "another-call"
	_, err = svc.liveSidebandHeaders(context.Background(), account, &otherCall)
	require.ErrorIs(t, err, ErrLiveIdentityMismatch)
	otherAccount := *account
	otherAccount.ID++
	_, err = svc.liveSidebandHeaders(context.Background(), &otherAccount, record)
	require.ErrorIs(t, err, ErrLiveIdentityMismatch)
	// The pre-existing field stays usable by an older server on rollback.
	plain, err := svc.liveAttestationCipher.Decrypt(record.AttestationCiphertext)
	require.NoError(t, err)
	require.Equal(t, "test-attestation", plain)
}

func TestPrepareLiveAttestationEncryptsHeaderAndReturnsExplicitProviderError(t *testing.T) {
	cipher := newLiveAttestationCipher(&config.Config{
		JWT: config.JWTConfig{Secret: "live-attestation-test-secret"},
	})
	service := &OpenAIGatewayService{
		liveAttestation:       liveAttestationStub{header: `{"v":1,"s":0,"t":"v1.test"}`},
		liveAttestationCipher: cipher,
	}
	header, ciphertext, err := service.prepareLiveAttestation(context.Background())
	require.NoError(t, err)
	require.Equal(t, `{"v":1,"s":0,"t":"v1.test"}`, header)
	require.NotContains(t, ciphertext, "v1.test")
	decrypted, err := cipher.Decrypt(ciphertext)
	require.NoError(t, err)
	require.Equal(t, header, decrypted)

	service.liveAttestation = liveAttestationStub{err: errors.New("macOS app missing")}
	_, _, err = service.prepareLiveAttestation(context.Background())
	var unavailable *LiveAttestationUnavailableError
	require.ErrorAs(t, err, &unavailable)
	require.Contains(t, unavailable.Error(), "macOS app missing")
}

func TestLiveMaxSessionDurationDefaultsAndOverrides(t *testing.T) {
	require.Equal(t, defaultLiveMaxSessionDuration, (&OpenAIGatewayService{}).liveMaxSessionDuration())
	require.Equal(
		t,
		90*time.Second,
		(&OpenAIGatewayService{cfg: &config.Config{
			Gateway: config.GatewayConfig{
				Live: config.GatewayLiveConfig{MaxSessionDurationSeconds: 90},
			},
		}}).liveMaxSessionDuration(),
	)
}

func TestLiveSidebandNormalCloseEndsCall(t *testing.T) {
	normalClose := coderws.CloseError{Code: coderws.StatusNormalClosure}
	require.ErrorIs(t, liveSidebandReadError(normalClose), ErrLiveCallNotFound)

	abnormalClose := coderws.CloseError{Code: coderws.StatusInternalError}
	require.Equal(t, abnormalClose, liveSidebandReadError(abnormalClose))
}

func TestLiveCreateFailoverUsesExistingOpenAIPolicy(t *testing.T) {
	service := &OpenAIGatewayService{}
	account := newOpenAIUpstreamErrorTestAccount()
	require.False(t, service.shouldFailoverLiveCreateError(account, &UpstreamFailoverError{
		StatusCode:   http.StatusBadRequest,
		ResponseBody: []byte(`{"error":{"message":"invalid session"}}`),
	}))
	require.True(t, service.shouldFailoverLiveCreateError(account, &UpstreamFailoverError{
		StatusCode: http.StatusForbidden,
	}))
	require.True(t, service.shouldFailoverLiveCreateError(account, &UpstreamFailoverError{
		StatusCode: http.StatusBadGateway,
	}))
	require.True(t, service.shouldFailoverLiveCreateError(account, errors.New("transport failed")))
}

func TestLiveCallIDFromLocation(t *testing.T) {
	callID, err := liveCallIDFromLocation("https://chatgpt.com/backend-api/codex/call_123?intent=quicksilver")
	require.NoError(t, err)
	require.Equal(t, "call_123", callID)

	callID, err = liveCallIDFromLocation("/backend-api/codex/call_456")
	require.NoError(t, err)
	require.Equal(t, "call_456", callID)
}

func TestRequestTypeLive(t *testing.T) {
	require.True(t, RequestTypeLive.IsValid())
	require.Equal(t, "live", RequestTypeLive.String())
	parsed, err := ParseUsageRequestType("live")
	require.NoError(t, err)
	require.Equal(t, RequestTypeLive, parsed)
}
