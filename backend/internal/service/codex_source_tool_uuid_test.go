package service

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	coderws "github.com/coder/websocket"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const sourceDeclarationID = "at_019ab321-4455-7677-8899-aabbccddeeff"

const sourceDeclarationInput = `"input":[
	{"type":"additional_tools","id":"` + sourceDeclarationID + `","role":"developer","tools":[{"type":"tool_search","execution":"client"}]},
	{"type":"item_reference","id":"` + sourceDeclarationID + `"},
	{"type":"message","role":"user","content":[{"type":"input_text","text":"find a tool"}]}]`

func requireSourceDeclaration(t *testing.T, wire []byte, want string) {
	t.Helper()
	require.Equal(t, want, gjson.GetBytes(wire, `input.#(type=="additional_tools").id`).String())
	require.Equal(t, want, gjson.GetBytes(wire, `input.#(type=="item_reference").id`).String())
	proof := AnalyzeOpenAIContinuationReplayProof(wire)
	require.True(t, proof.HasItemReference)
	require.Equal(t, OpenAIContinuationProofUnproven, proof.Verdict, "preserving a declaration ID must not authorize cross-account replay")
}

func TestCodexSourceToolUUIDsScope(t *testing.T) {
	c := codexSourceTestContext(codexSourceTestUA, "codex_cli_rs", "0.0.0")
	a := newOpenAIOAuthNamespaceTestAccount()
	require.True(t, preserveCodexSourceToolUUIDs(c, a))
	require.False(t, preserveCodexSourceToolUUIDs(c, &Account{Platform: PlatformOpenAI, Type: AccountTypeSetupToken}))
	require.False(t, preserveCodexSourceToolUUIDs(c, &Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}))
	require.False(t, preserveCodexSourceToolUUIDs(codexSourceTestContext(codexSourceTestUA, "other", "0.0.0"), a))
	require.False(t, preserveCodexSourceToolUUIDs(nil, a))
	for _, id := range []string{
		"at_019ab321-4455-4677-8899-aabbccddeeff", // v4
		"at_019ab321-4455-7677-c899-aabbccddeeff", // non-RFC variant
		"at_019AB321-4455-7677-8899-AABBCCDDEEFF", // noncanonical
	} {
		require.Equal(t, strings.ReplaceAll(id, "-", ""), normalizeCodexAdditionalToolsID(id, true))
	}

	// References can precede their declarations. A distinct legacy ID in the
	// same body must still be compacted, without changing opaque content.
	const legacy = "at_019ab321-4455-4677-8899-aabbccddeeff"
	body := []byte(`{"input":[{"type":"item_reference","id":"` + sourceDeclarationID + `"},{"type":"additional_tools","id":"` + sourceDeclarationID + `"},{"type":"item_reference","id":"` + legacy + `"},{"type":"additional_tools","id":"` + legacy + `"},{"type":"future_item","id":"` + legacy + `","number":9007199254740993}]}`)
	original := bytes.Clone(body)
	want := strings.Replace(string(body), legacy, strings.ReplaceAll(legacy, "-", ""), 2)
	got, changed, err := normalizeCodexAdditionalToolsIDsBody(body, true)
	require.NoError(t, err)
	require.True(t, changed)
	require.JSONEq(t, want, string(got))
	require.Equal(t, "9007199254740993", gjson.GetBytes(got, "input.4.number").Raw)
	require.Equal(t, original, body)
	var decoded map[string]any
	require.NoError(t, decodeOpenAIJSONUseNumber(body, &decoded))
	items := decoded["input"].([]any)
	normalized := normalizeCodexNativeAdditionalToolsIDs(items, true)
	require.Len(t, normalized, len(items))
	require.Equal(t, sourceDeclarationID, normalized[0].(map[string]any)["id"])
	require.Equal(t, sourceDeclarationID, normalized[1].(map[string]any)["id"])
	require.Equal(t, strings.ReplaceAll(legacy, "-", ""), normalized[2].(map[string]any)["id"])
	require.Equal(t, legacy, normalized[4].(map[string]any)["id"])
	require.Equal(t, legacy, items[2].(map[string]any)["id"])
}

func TestCodexSourceToolUUIDsHTTP(t *testing.T) {
	codexSourceTestState(t)
	for _, pass := range []bool{false, true} {
		for _, source := range []bool{false, true} {
			t.Run(fmt.Sprintf("passthrough=%t/source=%t", pass, source), func(t *testing.T) {
				version := "0.166.0"
				if source {
					version = "0.0.0"
				}
				check := func(account *Account, want, wireVersion string) {
					t.Helper()
					upstream := &httpUpstreamRecorder{resp: diagnosticContinuationSSE("resp_tools", "[]")}
					svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream, tiboRouteDisabled: true}
					account.Extra["openai_passthrough"] = pass
					c := codexSourceTestContext(strings.ReplaceAll(codexSourceTestUA, "0.0.0", version), "codex_cli_rs", version)
					body := []byte(`{"model":"gpt-6.1-sol","instructions":"test","stream":true,"store":false,` + sourceDeclarationInput + `}`)
					_, err := svc.Forward(context.Background(), c, account, body)
					require.NoError(t, err)
					require.Len(t, upstream.requests, 1)
					requireSourceDeclaration(t, upstream.lastBody, want)
					requireSourceDeclaration(t, body, sourceDeclarationID)
					require.Equal(t, wireVersion, upstream.lastReq.Header.Get("Version"))
				}
				legacy := newOpenAIOAuthNamespaceTestAccount()
				useCodexTestCustomRegistration(t, legacy)
				want := sourceDeclarationID
				if !source {
					want = strings.ReplaceAll(want, "-", "")
				}
				check(legacy, want, version)
				check(newOpenAIOAuthNamespaceTestAccount(), sourceDeclarationID, "0.180.0")
			})
		}
	}
}

func TestCodexSourceToolUUIDsNativeWS(t *testing.T) {
	for _, mode := range []string{OpenAIWSIngressModeCtxPool, OpenAIWSIngressModePassthrough} {
		t.Run(mode, func(t *testing.T) {
			cfg := newOpenAIWSExecutionScopeTestConfig()
			cfg.Gateway.OpenAIWS.ModeRouterV2Enabled = true
			upstream := &seededWSObservedConn{newStagedPassthroughConn()}
			dialer := &openAIWSQueueDialer{conns: []openAIWSClientConn{upstream}}
			pool := newOpenAIWSConnPool(cfg)
			pool.setClientDialerForTest(dialer)
			defer pool.Close()
			svc := &OpenAIGatewayService{cfg: cfg, openaiWSPool: pool, openaiWSPassthroughDialer: dialer, toolCorrector: NewCodexToolCorrector(), tiboRouteDisabled: true}
			account := newOpenAIOAuthNamespaceTestAccount()
			account.Extra["responses_websockets_v2_enabled"] = true
			account.Extra["openai_oauth_responses_websockets_v2_mode"] = mode
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			server, done := startPassthroughLifecycleServer(t, ctx, svc, account)
			defer server.Close()
			headers := codexSourceTestContext(codexSourceTestUA, "codex_cli_rs", "0.0.0").Request.Header
			client, _, err := coderws.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), &coderws.DialOptions{HTTPHeader: headers})
			require.NoError(t, err)
			defer client.CloseNow()
			for i, id := range []string{sourceDeclarationID, "at_019ab322-4455-7677-8899-aabbccddeeff"} {
				body := []byte(`{"type":"response.create","model":"gpt-6-astra",` + strings.ReplaceAll(sourceDeclarationInput, sourceDeclarationID, id) + `}`)
				require.NoError(t, client.Write(ctx, coderws.MessageText, body))
				wire := requirePassthroughUpstreamWrite(t, upstream.stagedPassthroughConn, 2*time.Second)
				requireSourceDeclaration(t, wire, id)
				resultID := fmt.Sprintf("resp_tools_%d", i)
				upstream.Send(string(autoContinuationEvent(resultID, "")))
				_, response, err := client.Read(ctx)
				require.NoError(t, err)
				require.Equal(t, resultID, gjson.GetBytes(response, "response.id").String())
			}
			_ = client.Close(coderws.StatusNormalClosure, "done")
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal("WS relay did not settle")
			}
			require.Equal(t, 1, dialer.DialCount())
			require.Empty(t, upstream.writes)
		})
	}
}
