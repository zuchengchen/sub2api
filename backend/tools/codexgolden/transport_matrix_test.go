//go:build linux

package main

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
	"github.com/stretchr/testify/require"
)

func TestMatrixExplicitTransport(t *testing.T) {
	for _, want := range []string{"go", "rust"} {
		got, err := selectGatewayTransport(matrixCLI, want)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	for _, invalid := range []string{"", "Go", "all", "rust\n", "go\x00rust", "auto"} {
		_, err := selectGatewayTransport(matrixCLI, invalid)
		require.Error(t, err)
	}
	for version, want := range map[string]string{rustReleaseCLI: "rust", "codex-cli 0.166.0": "go"} {
		got, err := selectGatewayTransport(version, "")
		require.NoError(t, err)
		require.Equal(t, want, got)
		_, err = selectGatewayTransport(version, want)
		require.Error(t, err)
	}
}

func TestMatrixMetadataBindsReleaseAndRoute(t *testing.T) {
	sha := strings.Repeat("a", 64)
	ref := captureMetadata{Version: matrixCLI, Commit: matrixCommit, BinaryHash: matrixPackage["bin/codex"], ModelsHash: matrixModels, Recorder: "backend/tools/codexgolden",
		PackageFilesHash: fixtureSHA(mustJSON(matrixPackage))}
	require.NoError(t, ref.validateMatrix())
	t.Setenv(matrixTransportEnv, "go")
	t.Setenv("CODEX_TRAFFIC_INGRESS_MODE", "ctx_pool")
	require.Error(t, ref.checkComparisonTarget())
	candidate := ref
	candidate.Recorder += " gateway"
	candidate.GatewayMode, candidate.GatewayTransport, candidate.GatewayBinaryHash = "ctx_pool", "go", sha
	candidate.GoEvidenceHashes = map[string]string{}
	for _, key := range append([]string{"native"}, fullScenarioNames...) {
		candidate.GoEvidenceHashes[key] = sha
	}
	require.NoError(t, candidate.validateMatrix())
	require.NoError(t, candidate.checkComparisonTarget())
	require.False(t, candidate.isRustGateway())
	require.True(t, candidate.requiresReleaseChecks())
	for _, fault := range []func(*captureMetadata){
		func(m *captureMetadata) { m.Commit = "" },
		func(m *captureMetadata) { m.PackageFilesHash = "" },
		func(m *captureMetadata) { m.BinaryHash = sha },
		func(m *captureMetadata) { m.ModelsHash = sha },
		func(m *captureMetadata) { m.GatewayTransport = "" },
		func(m *captureMetadata) { m.GatewayBinaryHash = sha + "\n" },
		func(m *captureMetadata) { m.GatewayTransport = "rust" },
		func(m *captureMetadata) { m.GoEvidenceHashes = nil },
		func(m *captureMetadata) { m.RustBinaryHash = sha },
		func(m *captureMetadata) { m.Recorder = ref.Recorder },
		func(m *captureMetadata) { m.Version = rustReleaseCLI },
	} {
		bad := candidate
		fault(&bad)
		require.Error(t, bad.validateMatrix())
	}
	candidate.GatewayTransport, candidate.GoEvidenceHashes = "rust", nil
	candidate.RustBinaryHash = sha
	require.NoError(t, candidate.validateMatrix())
	require.True(t, candidate.isRustGateway())
	require.Error(t, candidate.checkComparisonTarget())
	t.Setenv(matrixTransportEnv, "rust")
	require.NoError(t, candidate.checkComparisonTarget())
	t.Setenv("CODEX_TRAFFIC_INGRESS_MODE", "passthrough")
	require.Error(t, candidate.checkComparisonTarget())
}

func TestMatrixGoNativeAndScenarioEvidence(t *testing.T) {
	const endpoint = "chatgpt.com"
	digest := strings.Repeat("c", 64)
	first := rustSocketEvidence{WorkerPID: 851, Executable: digest, Socket: "642", ProxySource: "127.0.0.1:5100", Proxy: "127.0.0.1:5101", UpstreamSource: "127.0.0.1:5102", Upstream: "127.0.0.1:5103", Authority: endpoint + ":443", Connection: 1}
	second := first
	second.Socket, second.Connection, second.ProxySource, second.UpstreamSource = "645", 2, "127.0.0.1:5104", "127.0.0.1:5105"
	before := codextransport.Status{Mode: "off", Version: "0.180.0"}
	p := goProof{Contract: "go_gateway_v1", Scenario: "native", Mode: "ctx_pool", Trust: "custom_ca_rustls_h2", Gateway: 851, Executable: digest, Raw: digest, Started: 1, Completed: 2, Sockets: []rustSocketEvidence{first, second}, Before: before, After: before}
	p.After.HTTP.GoAttempts, p.After.WS.GoAttempts = 1, 1
	require.NoError(t, p.validate(nil))
	q := p
	q.After.WS.GoAttempts = 0
	require.Error(t, q.validate(nil))
	p.Scenario = "ws_initial"
	p.After.HTTP.GoAttempts = 2
	rows := []record{
		{Hop: "gateway_upstream", Kind: "http_request", Conn: 1, TLS: &clientHello{ServerName: endpoint}},
		{Hop: "gateway_upstream", Kind: "http_request", Conn: 1, TLS: &clientHello{ServerName: endpoint}},
		{Hop: "gateway_upstream", Kind: "ws_handshake", Conn: 2, TLS: &clientHello{ServerName: endpoint}},
		{Hop: "gateway_upstream", Kind: "ws_message", Conn: 2, TLS: &clientHello{ServerName: endpoint}},
	}
	require.NoError(t, p.validate(rows))
	for _, fault := range []func(*goProof){
		func(g *goProof) { g.After.HTTP.GoAttempts-- },
		func(g *goProof) { g.After.Fallback++ },
		func(g *goProof) { g.After.HTTP.RustAttempts++ },
		func(g *goProof) { g.Before.WS.RustWrites++ },
		func(g *goProof) { g.Sockets[0].WorkerPID++ },
		func(g *goProof) { g.Sockets[0].Authority = "auth.openai.com:443" },
		func(g *goProof) { g.Sockets[0].Executable = strings.Repeat("b", 64) },
		func(g *goProof) { g.Sockets[0].Socket = g.Sockets[1].Socket },
		func(g *goProof) { g.Sockets = g.Sockets[:1] },
		func(g *goProof) { g.After.Mode = "all" },
	} {
		q = p
		q.Sockets = append([]rustSocketEvidence{}, p.Sockets...)
		fault(&q)
		require.Error(t, q.validate(rows))
	}
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "raw"), 0700))
	raw := []byte("{\"note\":\"0 errors\\n--- FAIL: test\"}\n")
	path := goProofSource(dir, p.Scenario)
	require.NoError(t, os.WriteFile(path, raw, 0600))
	p.Raw = fixtureSHA(raw)
	m := captureMetadata{GatewayMode: p.Mode, GatewayBinaryHash: p.Executable, TLSMode: p.Trust, GoEvidenceHashes: map[string]string{}}
	verify := func(wire []byte) error {
		m.GoEvidenceHashes[p.Scenario] = fixtureSHA(wire)
		require.NoError(t, os.WriteFile(filepath.Join(dir, p.Scenario+"-go.json"), wire, 0600))
		_, err := readGoProof(dir, p.Scenario, m)
		return err
	}
	stable := append(mustJSON(p), '\n')
	require.NoError(t, verify(stable))
	for _, bad := range [][]byte{stable[:len(stable)-1], stable[:len(stable)/2], append(bytes.Clone(stable), stable...), bytes.Replace(stable, []byte(`"gateway_pid":851`), []byte(`"gateway_pid":851,"gateway_pid":851`), 1)} {
		require.Error(t, verify(bad))
	}
	require.NoError(t, os.WriteFile(path, raw[:len(raw)-1], 0600))
	require.Error(t, verify(stable))
}

func TestMatrixGoProxySocketOwner(t *testing.T) {
	self, err := attestProcess(os.Getpid(), "")
	require.NoError(t, err)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	conn, err := net.Dial("tcp4", ln.Addr().String())
	require.NoError(t, err)
	accepted, err := ln.Accept()
	require.NoError(t, err)
	defer accepted.Close()
	inode, err := self.owns(accepted)
	require.NoError(t, err)
	require.NotEmpty(t, inode)
	require.NoError(t, conn.Close())
	_, err = self.owns(accepted)
	require.Error(t, err)
}
