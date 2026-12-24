//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func statsigTestRow(refreshed bool) record {
	claims := map[string]any{"exp": 4102444800, "https://api.openai.com/auth": goldenAuthClaims()}
	if refreshed {
		claims["golden_refreshed"] = true
	}
	body := mustJSON(map[string]any{
		"target_app": "PUBLIC-EVERYTHING-LEAKS-codex-cli", "stable_id": "12345678-1234-4234-8234-123456789012",
		"app_version": "0.180.0", "locale": nil, "system_name": "linux", "system_version": "6.12", "window_type": "exec", "brand_name": "codex",
	})
	return record{Seq: 1, Conn: 1, ConnReq: 1, Kind: "http_request", Method: "POST", Target: statsigPath, Proto: "HTTP/1.1", BodyJSON: body, BodyWireLen: len(body),
		TLS: &clientHello{ServerName: "<UPSTREAM>", CipherSuites: []uint16{4865}, Extensions: []uint16{13}},
		Headers: []headerKV{{"host", "<UPSTREAM>"}, {"content-type", "application/json"}, {"content-length", strconv.Itoa(len(body))},
			{"user-agent", "codex_exec/0.180.0 (Linux 6.12; x86_64) xterm-256color"}, {"chatgpt-account-id", "acct-golden"}, {"authorization", "Bearer " + fakeJWT(claims)}}}
}

func TestStatsigBootstrapShape(t *testing.T) {
	const native = "system_roots_namespace"
	require.NoError(t, validateStatsig(statsigTestRow(false), "linux", native, false))
	for name, change := range map[string]func(*record){
		"method":          func(r *record) { r.Method = "GET" },
		"kind":            func(r *record) { r.Kind = "ws_handshake" },
		"path":            func(r *record) { r.Target += "/other" },
		"query":           func(r *record) { r.Target += "?x=1" },
		"foreign-host":    func(r *record) { r.Headers[0].Value = "outside.invalid" },
		"foreign-server":  func(r *record) { r.TLS.ServerName = "outside.invalid" },
		"duplicate-host":  func(r *record) { r.Headers = append(r.Headers, headerKV{"Host", "<UPSTREAM>"}) },
		"unexpected-auth": func(r *record) { r.Headers[5].Value = "Bearer other" },
		"wrong-client":    func(r *record) { r.Headers[3].Value = strings.ReplaceAll(r.Headers[3].Value, "0.180.0", "0.177.3") },
		"mime":            func(r *record) { r.Headers[1].Value = "text/plain" },
		"truncated":       func(r *record) { r.BodyWireLen-- },
	} {
		t.Run(name, func(t *testing.T) {
			r := statsigTestRow(false)
			change(&r)
			require.Error(t, validateStatsig(r, "linux", native, false))
		})
	}
	for _, change := range [][2]string{
		{"0.180.0", "0.177.3"}, {`"locale":null`, `"locale":false`}, {`"locale":null`, `"unknown":null`},
		{`"locale":null`, `"locale":null,"loc\u0061le":"C"`}, {`"locale":null`, `"locale":null,"extra":1`},
		{`"window_type":"exec"`, `"window_type":"cli"`}, {"linux", "macos"}, {"6.12", "7.11"}, {"12345678-", "corrupt-"},
	} {
		r := statsigTestRow(false)
		b := strings.Replace(string(r.BodyJSON), change[0], change[1], 1)
		require.NotEqual(t, string(r.BodyJSON), b)
		r.BodyJSON = []byte(b)
		r.BodyWireLen = len(b)
		r.Headers[2].Value = strconv.Itoa(len(b))
		require.NoError(t, validateRecord(r))
		require.Error(t, validateStatsig(r, "linux", native, false))
	}
	r := statsigTestRow(false)
	r.Proto = "HTTP/2.0"
	r.H2 = &h2Observation{StreamID: 1, Settings: []h2Setting{{ID: 1, Value: 4096}}}
	r.Headers = append([]headerKV{{":method", "POST"}, {":scheme", "https"}, {":authority", "<UPSTREAM>"}, {":path", statsigPath}}, r.Headers[1:]...)
	require.NoError(t, validateStatsig(r, "linux", "custom_ca_rustls_h2", false))
	require.Error(t, validateStatsig(r, "linux", native, false))
	r.Headers[2].Value = "outside.invalid"
	require.Error(t, validateStatsig(r, "linux", "custom_ca_rustls_h2", false))
}

func TestStatsigBootstrapProjection(t *testing.T) {
	base := captureMetadata{Version: matrixCLI, Commit: matrixCommit, TLSMode: "system_roots_namespace", Recorder: "backend/tools/codexgolden"}
	cand := base
	cand.Recorder += " gateway"
	series := func(gateway bool, rows ...record) map[recordKey]record {
		m := map[recordKey]record{}
		for i, r := range rows {
			r.Seq = i + 1
			if gateway {
				r.Hop = "gateway_upstream"
				if r.Target == statsigPath {
					r.Hop = "cli_bootstrap"
				}
			}
			m[recordKey{r.Conn, r.Seq}] = r
		}
		return m
	}
	bootstrap := statsigTestRow(false)
	retry := statsigTestRow(true)
	core := record{Conn: 2, Kind: "ws_handshake", Method: "GET", Target: "/backend-api/codex/responses"}
	refresh := record{Conn: 3, Kind: "http_request", Method: "POST", Target: "/oauth/token"}
	direct := series(false, bootstrap, core, refresh, retry)
	gateway := series(true, bootstrap, core, refresh)
	l, r, positions, err := matrixStatsigInputs(wsRefreshRecording, base, cand, direct, gateway)
	require.NoError(t, err)
	require.Equal(t, [2][]int{{1, 4}, {1}}, positions)
	require.Len(t, direct, 4)
	require.Len(t, gateway, 3)
	require.Len(t, l, 2)
	require.Len(t, r, 2)
	_, _, err = gatewayComparisonInputs(l, r)
	require.NoError(t, err)
	require.False(t, gatewayDriverTarget(statsigPath))
	_, _, err = gatewayComparisonInputs(direct, gateway)
	require.Error(t, err)
	_, _, _, err = matrixStatsigInputs("ws_initial.jsonl", base, cand, series(false, bootstrap, core), series(true, bootstrap, core))
	require.NoError(t, err)
	for _, pair := range [][2]map[recordKey]record{
		{series(false, core, refresh, retry), gateway},
		{series(false, core, bootstrap, refresh, retry), gateway},
		{series(false, bootstrap, core, retry, refresh), gateway},
		{series(false, bootstrap, core, refresh, bootstrap), gateway},
		{series(false, bootstrap, core, refresh), gateway},
		{direct, series(true, bootstrap, core, refresh, retry)},
		{direct, series(true, core, refresh)},
		{direct, series(false, bootstrap, core, refresh)},
	} {
		_, _, _, err = matrixStatsigInputs(wsRefreshRecording, base, cand, pair[0], pair[1])
		require.Error(t, err)
	}
	old := base
	old.Version = "codex-cli 0.177.3"
	_, _, _, err = matrixStatsigInputs(wsRefreshRecording, old, cand, direct, gateway)
	require.Error(t, err)
	old = base
	old.Commit = strings.Repeat("0", 40)
	_, _, _, err = matrixStatsigInputs(wsRefreshRecording, old, cand, direct, gateway)
	require.Error(t, err)
	bootstrap.Hop = "gateway_upstream"
	gateway[recordKey{1, 1}] = bootstrap
	_, _, _, err = matrixStatsigInputs(wsRefreshRecording, base, cand, direct, gateway)
	require.Error(t, err)
}

func TestStatsigBootstrapPhysicalOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bootstrap.jsonl")
	r := statsigTestRow(false)
	a := string(mustJSON(r)) + "\n"
	r.Seq = 2
	b := string(mustJSON(r)) + "\n"
	write := func(s string) error {
		require.NoError(t, os.WriteFile(path, []byte(s), 0600))
		_, err := readScenarioMap(path, true)
		return err
	}
	require.NoError(t, write(a+b))
	require.Error(t, write(b+a))
	require.Error(t, write(a+a))
	require.Error(t, write(`{"s\u0065q":1,`+a[1:]))
	require.Error(t, write(a+b[:len(b)/2]))
	require.Error(t, write(""))
}
