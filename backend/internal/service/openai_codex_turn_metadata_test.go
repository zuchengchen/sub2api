package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCodexTurnMetadataRewritePreservesHeaderSafeJSON(t *testing.T) {
	account := newTestOAuthAccount(1, map[string]any{codexFingerprintModeExtraKey: "session"})
	account.Credentials = map[string]any{"chatgpt_account_id": "test-account"}
	ids := resolveCodexFingerprintIDsFromRequest(account, http.Header{})
	require.NotNil(t, ids)

	rewriters := map[string]func(*testing.T, string) string{
		"account_header": func(t *testing.T, raw string) string {
			h := make(http.Header)
			h.Set(openAIWSTurnMetadataHeader, raw)
			applyCodexAccountIdentityHeaders(h, account, 77)
			return h.Get(openAIWSTurnMetadataHeader)
		},
		"account_body_map": func(t *testing.T, raw string) string {
			cm := map[string]any{openAIWSTurnMetadataHeader: raw}
			require.True(t, applyCodexAccountIdentityClientMetadataMap(map[string]any{"client_metadata": cm}, account, 77, ""))
			value, ok := cm[openAIWSTurnMetadataHeader].(string)
			require.True(t, ok)
			return value
		},
		"account_body_raw": func(t *testing.T, raw string) string {
			body, err := json.Marshal(map[string]any{"client_metadata": map[string]any{openAIWSTurnMetadataHeader: raw}})
			require.NoError(t, err)
			updated, changed, err := applyCodexAccountIdentityClientMetadataRaw(body, account, 77, "")
			require.NoError(t, err)
			require.True(t, changed)
			return gjson.GetBytes(updated, "client_metadata."+openAIWSTurnMetadataHeader).String()
		},
		"fingerprint_header": func(t *testing.T, raw string) string {
			h := make(http.Header)
			h.Set(openAIWSTurnMetadataHeader, raw)
			applyCodexFingerprintHeaders(h, ids)
			return h.Get(openAIWSTurnMetadataHeader)
		},
		"fingerprint_body_map": func(t *testing.T, raw string) string {
			cm := map[string]any{openAIWSTurnMetadataHeader: raw}
			require.True(t, applyCodexFingerprintClientMetadata(map[string]any{"client_metadata": cm}, ids))
			value, ok := cm[openAIWSTurnMetadataHeader].(string)
			require.True(t, ok)
			return value
		},
		"fingerprint_body_raw": func(t *testing.T, raw string) string {
			body, err := json.Marshal(map[string]any{"client_metadata": map[string]any{openAIWSTurnMetadataHeader: raw}})
			require.NoError(t, err)
			updated, changed, err := applyCodexFingerprintClientMetadataRaw(body, ids)
			require.NoError(t, err)
			require.True(t, changed)
			return gjson.GetBytes(updated, "client_metadata."+openAIWSTurnMetadataHeader).String()
		},
	}

	for _, raw := range []string{
		`{"installation_id":"client-install","workspaces":{"C:\\work\\中文🚀":{}}}`,
		`{"installation_id":"client-install","workspaces":{"C:\\work\\中文🚀":{"label":"café"}},"literal":"\\u4e2d","quote":"\"\\","controls":"\b\f\n\r\t\u0000\u007f","timestamp":1789302780858,"enabled":true}`,
		`{"installation_id":"client-install","workspaces":{"C:\\work\\\u4e2d\u6587\ud83d\ude80":{"label":"caf\u00e9"}},"literal":"\\u4e2d","quote":"\"\\","controls":"\b\f\n\r\t\u0000\u007f","timestamp":1789302780858,"enabled":true}`,
		`{"installation_id":"client-install","workspaces":{"C:\\work\\ascii":{}},"literal":"\\u4e2d"}`,
	} {
		var original map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &original))
		for name, rewrite := range rewriters {
			t.Run(name, func(t *testing.T) {
				updated := rewrite(t, raw)
				var decoded map[string]any
				require.NoError(t, json.Unmarshal([]byte(updated), &decoded))
				for key, value := range original {
					if key != "installation_id" {
						require.Equal(t, value, decoded[key], key)
					}
				}
				require.NotEqual(t, original["installation_id"], decoded["installation_id"])
				for _, b := range []byte(updated) {
					require.True(t, b >= 0x20 && b < 0x7f, "non-printable ASCII header byte: 0x%02x", b)
				}
			})
		}
	}
}

func TestCodex180TurnMetadataPreservesSamplingLineage(t *testing.T) {
	const sample = "9f9e58ec-b81e-4654-ace0-79fd107b3ea1"
	const turn = `{"request_kind":"turn","sampling_request_id":"` + sample + `","predecessor_response_ids":["resp_synthetic"],"thread_source":"user"}`
	for _, registration := range []string{"", "alternate"} {
		t.Run("registration="+registration, func(t *testing.T) {
			s := &OpenAIGatewayService{}
			account := &Account{ID: 11, Type: AccountTypeOAuth, Platform: PlatformOpenAI, Credentials: map[string]any{"client_id": registration}}
			h := http.Header{"Version": {"0.180.0"}, "Originator": {"codex_exec"}}
			input := []any{map[string]any{"type": "message", "role": "user", "content": sample}}
			payload := map[string]any{"model": "gpt-5.4", "input": input, "client_metadata": map[string]any{openAIWSTurnMetadataHeader: turn}}
			raw, err := json.Marshal(payload)
			require.NoError(t, err)
			view, changed, err := s.normalizeCodexRequestMetadata(raw, h, account, false)
			require.NoError(t, err)
			require.True(t, changed)
			require.Equal(t, sample, gjson.GetBytes(view, "input.0.content").String())
			cm := gjson.GetBytes(view, "client_metadata")
			meta := cm.Get(openAIWSTurnMetadataHeader).Str
			require.Equal(t, sample, gjson.Get(meta, "sampling_request_id").Str)
			require.Equal(t, "resp_synthetic", gjson.Get(meta, "predecessor_response_ids.0").Str)
			req := &http.Request{Header: h}
			next, err := s.applyCodexHTTPWireMetadata(req, view, account)
			require.NoError(t, err)
			meta = gjson.GetBytes(next, "client_metadata."+openAIWSTurnMetadataHeader).Str
			require.Equal(t, sample, gjson.GetBytes(next, "input.0.content").Str)
			header := h.Get(openAIWSTurnMetadataHeader)
			require.Equal(t, "turn", gjson.Get(header, "request_kind").Str)
			if registration == "" {
				require.Equal(t, "codex_exec", cm.Get("originator").Str)
				require.NotContains(t, header, "sampling_request_id")
				require.NotContains(t, header, "predecessor_response_ids")
				require.Contains(t, meta, `"sampling_request_id":"`+sample+`","predecessor_response_ids":["resp_synthetic"],"thread_source":"user"`)
			} else {
				require.False(t, cm.Get("originator").Exists())
				require.Equal(t, sample, gjson.Get(header, "sampling_request_id").Str)
				require.Contains(t, meta, `"predecessor_response_ids":["resp_synthetic"],"sampling_request_id":"`+sample+`"}`)
			}
		})
	}
}

func TestCodex180TurnMetadataProfileScope(t *testing.T) {
	s := &OpenAIGatewayService{}
	const raw = `{"request_kind":"turn","sandbox":"test","sampling_request_id":"same","predecessor_response_ids":[],"arbitrary":{"sampling_request_id":"nested"}}`
	for _, tc := range []struct {
		version, registration string
		pinned                bool
	}{
		{"0.180.0", "", true}, {"0.177.3", "", false}, {"0.180.0", "other", false},
	} {
		t.Run(tc.version+tc.registration, func(t *testing.T) {
			a := newOpenAIOAuthNamespaceTestAccount()
			a.Credentials["client_id"] = tc.registration
			h := http.Header{"Version": {tc.version}}
			cm := map[string]any{openAIWSTurnMetadataHeader: raw}
			payload := map[string]any{"client_metadata": cm, "model": "gpt-5.4"}
			s.applyCodexWireLaneMetadata(payload, h, a, "turn", true)
			meta := cm[openAIWSTurnMetadataHeader].(string)
			header := h.Get(openAIWSTurnMetadataHeader)
			for _, key := range []string{"sampling_request_id", "predecessor_response_ids"} {
				require.True(t, gjson.Get(meta, key).Exists())
				require.Equal(t, !tc.pinned, gjson.Get(header, key).Exists())
			}
			require.Equal(t, "nested", gjson.Get(header, "arbitrary.sampling_request_id").Str)
			if tc.pinned {
				require.Contains(t, meta, `"sampling_request_id":"same","predecessor_response_ids":[],"sandbox":"test"`)
			} else {
				require.Contains(t, meta, `"arbitrary":{"sampling_request_id":"nested"},"model":"gpt-5.4","predecessor_response_ids":[],"sampling_request_id":"same"}`)
			}
		})
	}
	for _, value := range []string{`{"request_kind":"turn","opaque":9007199254740993}`, `{"sampling_request_id":"a","sampling_request_id":"b"}`, `{"sampling_request_id":`} {
		require.Equal(t, value, orderCodexNativeSamplingMetadata(value))
	}
	header, err := codexTurnMetadataHeaderJSON([]byte(`{"sampling_request_id":"a","sampling_request_id":"b","predecessor_response_ids":[],"request_kind":"turn"}`), true)
	require.NoError(t, err)
	require.JSONEq(t, `{"request_kind":"turn"}`, string(header))
}

func TestCodex180NativeWSSamplingProjection(t *testing.T) {
	codexSourceTestState(t)
	for _, mode := range []string{OpenAIWSIngressModeCtxPool, OpenAIWSIngressModePassthrough} {
		for _, registration := range []string{"", "other"} {
			t.Run(mode+"/"+registration, func(t *testing.T) {
				cfg := newOpenAIWSExecutionScopeTestConfig()
				cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
				conn := &seededWSObservedConn{newStagedPassthroughConn()}
				dialer := &seededWSObservedDialer{conn: conn, headers: make(chan http.Header, 4)}
				pool := newOpenAIWSConnPool(cfg)
				pool.setClientDialerForTest(dialer)
				defer pool.Close()
				svc := &OpenAIGatewayService{cfg: cfg, tiboRouteDisabled: true, openaiWSPool: pool, openaiWSPassthroughDialer: dialer, toolCorrector: NewCodexToolCorrector()}
				account := newOpenAIOAuthNamespaceTestAccount()
				account.Credentials["client_id"] = registration
				account.Extra["responses_websockets_v2_enabled"] = true
				account.Extra["openai_oauth_responses_websockets_v2_mode"] = mode
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
				defer cancel()
				server, done := startPassthroughLifecycleServer(t, ctx, svc, account)
				defer server.Close()
				h := codexSourceTestContext("codex_exec/0.180.0", "codex_exec", "0.180.0").Request.Header
				h.Set(openAIWSTurnMetadataHeader, `{"request_kind":"turn","sampling_request_id":"header-only","predecessor_response_ids":["header-only"]}`)
				client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), &coderws.DialOptions{HTTPHeader: h})
				require.NoError(t, err)
				defer client.CloseNow()
				for i, id := range []string{"ab123456-0000-4000-8000-123456789abc", "cd123456-0000-4000-9000-123456789abc"} {
					turn := `{"sandbox":"test","predecessor_response_ids":["resp_b","resp_a"],"request_kind":"turn","sampling_request_id":"` + id + `","custom":{"n":9007199254740993}}`
					body := []byte(`{"type":"response.create","model":"gpt-6-astra","input":[{"type":"message","role":"user","content":"` + id + `"}],"client_metadata":{"x-codex-turn-metadata":` + fmt.Sprintf("%q", turn) + `}}`)
					require.NoError(t, client.Write(ctx, coderws.MessageText, body))
					wire := requirePassthroughUpstreamWrite(t, conn.stagedPassthroughConn, 2*time.Second)
					meta := gjson.GetBytes(wire, "client_metadata."+openAIWSTurnMetadataHeader).Str
					require.Contains(t, gjson.GetBytes(wire, "input").Raw, id)
					require.Equal(t, id, gjson.Get(meta, "sampling_request_id").Str)
					require.Equal(t, `["resp_b","resp_a"]`, gjson.Get(meta, "predecessor_response_ids").Raw)
					require.Equal(t, "9007199254740993", gjson.Get(meta, "custom.n").Raw)
					if registration == "" {
						require.Contains(t, meta, `"sampling_request_id":"`+id+`","predecessor_response_ids":["resp_b","resp_a"],"sandbox":"test"`)
					} else {
						require.Contains(t, meta, `"sandbox":"test","predecessor_response_ids":["resp_b","resp_a"]`)
					}
					result := fmt.Sprintf("resp_sample_%d", i)
					conn.Send(string(autoContinuationEvent(result, "")))
					_, event, err := client.Read(ctx)
					require.NoError(t, err)
					require.Equal(t, result, gjson.GetBytes(event, "response.id").Str)
				}
				_ = client.Close(coderws.StatusNormalClosure, "done")
				select {
				case err := <-done:
					require.NoError(t, err)
				case <-ctx.Done():
					t.Fatal("WS relay did not settle")
				}
				select {
				case upstream := <-dialer.headers:
					metadata := upstream.Get(openAIWSTurnMetadataHeader)
					require.NotEmpty(t, metadata)
					require.Equal(t, registration != "", gjson.Get(metadata, "sampling_request_id").Exists())
					require.Equal(t, registration != "", gjson.Get(metadata, "predecessor_response_ids").Exists())
				default:
					t.Fatal("missing upstream handshake")
				}
			})
		}
	}
}
