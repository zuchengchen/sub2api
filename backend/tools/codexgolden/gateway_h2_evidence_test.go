//go:build linux

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func gatewayTestH2End(frames ...h2FrameSummary) *h2ReadEnd {
	for i := range frames {
		frames[i].Index = i + 1
		frames[i].TypeName = h2FrameTypeName(frames[i].Type)
	}
	return &h2ReadEnd{FrameTraceVersion: h2FrameTraceVersion, FrameDirection: "client_to_fixture",
		FrameTraceLimit: maxH2FrameTraceFrames, Phase: "frame", Frames: append([]h2FrameSummary{}, frames...),
		CompletedFrames: len(frames), CleanPeerClose: true}
}

func TestGatewayH2Ingress(t *testing.T) {
	headers := h2FrameSummary{Type: 1, StreamID: 1, Flags: 4}
	data := h2FrameSummary{Type: 0, StreamID: 1, Flags: 1, Length: 4089}
	get := h2FrameSummary{Type: 1, StreamID: 1, Flags: 5}
	cancel := uint32(8)
	rst := h2FrameSummary{Type: 3, StreamID: 1, Length: 4, ErrorCode: &cancel}
	for _, tc := range []string{"valid", "statsig", "sibling", "two posts", "wrong post index", "ingress reset", "upstream reset", "unmapped reset",
		"other driver", "duplicate", "wrong stream", "wrong target", "missing TLS", "missing ends", "extra stream",
		"missing mapped stream", "unknown upstream", "post count", "missing POST", "missing GET", "wrong side"} {
		t.Run(tc, func(t *testing.T) {
			local := &clientHello{ServerName: "localhost", ALPN: []string{"h2"}}
			remote := &clientHello{ServerName: "chatgpt.com", ALPN: []string{"h2"}}
			hellos := map[int]*clientHello{1: local, 2: local, 3: local, 4: remote, 5: local, 20: local}
			ends := map[int]*h2ReadEnd{
				1: gatewayTestH2End(get), 2: gatewayTestH2End(get),
				3: gatewayTestH2End(headers, data, rst), 4: gatewayTestH2End(get),
				5: gatewayTestH2End(headers, data), 20: gatewayTestH2End(headers, h2FrameSummary{Type: 0, StreamID: 1, Length: 16384}, data),
			}
			driver := record{Seq: 1, Conn: 3, ConnReq: 1, Kind: "http_request", Proto: "HTTP/2.0", Method: "POST", Target: "/backend-api/codex/analytics-events/events", Hop: "cli_bootstrap", TLS: local, H2: &h2Observation{StreamID: 1}}
			core := record{Seq: 2, Conn: 4, ConnReq: 1, Kind: "http_request", Proto: "HTTP/2.0", Method: "GET", Target: "/backend-api/codex/models", Hop: "gateway_upstream", TLS: remote, H2: &h2Observation{StreamID: 1}}
			routes := map[string]int{"GET /backend-api/codex/models": 2, "POST /backend-api/codex/responses": 2}
			switch tc {
			case "statsig":
				driver.Target = statsigPath
			case "sibling":
				ends[3] = gatewayTestH2End(headers, data, h2FrameSummary{Type: 1, StreamID: 3, Flags: 5}, rst)
				delete(ends, 2)
				delete(hellos, 2)
			case "two posts", "wrong post index":
				// The second POST belongs to the driver. Both rows can agree
				// on stream 3 while contradicting its physical request index.
				h, d, c := headers, data, rst
				h.StreamID, d.StreamID, c.StreamID = 3, 3, 3
				ends[3] = gatewayTestH2End(headers, data, h, d, c)
				delete(ends, 5)
				delete(hellos, 5)
				driver.H2.StreamID = 3
				if tc == "two posts" {
					driver.ConnReq = 2
				}
			case "ingress reset":
				// The final POST sent 20,473 bytes and END_STREAM before CANCEL.
				ends[20] = gatewayTestH2End(append(ends[20].Frames, rst)...)
			case "upstream reset":
				ends[4] = gatewayTestH2End(get, rst)
			case "unmapped reset":
				ends[2] = gatewayTestH2End(get, rst)
			case "other driver":
				driver.Target = "/backend-api/ps/mcp"
			case "missing TLS":
				delete(hellos, 20)
			case "missing ends":
				delete(ends, 20)
			case "extra stream":
				ends[5] = gatewayTestH2End(headers, data, h2FrameSummary{Type: 1, StreamID: 3, Flags: 5})
			case "missing mapped stream":
				ends[4] = gatewayTestH2End()
			case "unknown upstream":
				hellos[1] = remote
			case "post count":
				routes["POST /backend-api/codex/responses"] = 1
			case "missing POST":
				ends[5] = gatewayTestH2End()
				routes["POST /backend-api/codex/responses"] = 1
			case "missing GET":
				ends[1] = gatewayTestH2End()
				routes["GET /backend-api/codex/models"] = 1
			case "wrong side":
				driver.Hop = "gateway_upstream"
			}
			rows := []record{driver, core}
			if tc == "duplicate" {
				dup := driver
				dup.Seq = 3
				rows = append(rows, dup)
			}
			raw := map[recordKey]record{}
			for _, row := range rows {
				raw[recordKey{row.Conn, row.Seq}] = row
			}
			if tc == "wrong stream" {
				rows[0].H2 = &h2Observation{StreamID: 3}
			}
			if tc == "wrong target" {
				rows[0].Target = statsigPath
			}
			err := validateGatewayH2("http_fallback_tool_loop", ends, hellos, raw, rows, routes)
			switch tc {
			case "valid", "statsig", "sibling", "two posts":
				require.NoError(t, err)
			case "ingress reset":
				require.ErrorContains(t, err, "RST_STREAM conn=20 stream=1")
			default:
				require.Error(t, err)
			}
		})
	}
}

func TestGatewayH2Boundaries(t *testing.T) {
	zero, failed := uint32(0), uint32(1)
	goaway := h2FrameSummary{Type: 7, Length: 8, LastStreamID: &zero, ErrorCode: &zero}
	end := gatewayTestH2End()
	end.Phase = "preface"
	_, err := gatewayH2Streams(end)
	require.NoError(t, err)
	end.PartialBytes = 1
	_, err = gatewayH2Streams(end)
	require.Error(t, err)
	first := h2FrameSummary{Type: 1, StreamID: 1, Flags: 1}
	_, err = gatewayH2Streams(gatewayTestH2End(first))
	require.Error(t, err)
	_, err = gatewayH2Streams(gatewayTestH2End(first, h2FrameSummary{Type: 9, StreamID: 1, Flags: 4}))
	require.NoError(t, err)
	end = gatewayTestH2End(h2FrameSummary{Type: 4}, goaway)
	_, err = gatewayH2Streams(end)
	require.NoError(t, err)
	for name, change := range map[string]func(*h2ReadEnd){
		"missing frame": func(e *h2ReadEnd) { e.CompletedFrames++ },
		"wrong index":   func(e *h2ReadEnd) { e.Frames[0].Index++ },
		"type conflict": func(e *h2ReadEnd) { e.Frames[0].Type = 3 },
		"overflow":      func(e *h2ReadEnd) { e.FrameTraceOverflow = true },
		"partial":       func(e *h2ReadEnd) { e.PartialBytes = 1 },
		"unfinished":    func(e *h2ReadEnd) { e.PendingStreams = []uint32{1} },
		"missing end": func(e *h2ReadEnd) {
			e.Frames[0] = h2FrameSummary{Index: 1, Type: 1, TypeName: "HEADERS", StreamID: 1, Flags: 4}
		},
		"unknown reset": func(e *h2ReadEnd) {
			e.Frames[0] = h2FrameSummary{Index: 1, Type: 3, TypeName: "RST_STREAM", StreamID: 1, Length: 4, ErrorCode: &failed}
		},
		"failed goaway": func(e *h2ReadEnd) { e.Frames[1].ErrorCode = &failed },
		"missing code":  func(e *h2ReadEnd) { e.Frames[1].ErrorCode = nil },
	} {
		t.Run(name, func(t *testing.T) {
			e := gatewayTestH2End(h2FrameSummary{Type: 4}, goaway)
			change(e)
			_, err := gatewayH2Streams(e)
			require.Error(t, err)
		})
	}
}

func TestGatewayH2SidecarIntegrity(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "raw"), 0700))
	const scenario = "ws_initial"
	prefix := filepath.Join(dir, "raw", scenario)
	hello := &clientHello{ServerName: "localhost", ALPN: []string{"h2"}}
	get := h2FrameSummary{Type: 1, StreamID: 1, Flags: 5}
	writeJSON(prefix+"-tls-connections.json", map[int]*clientHello{1: hello, 2: hello, 3: hello})
	writeJSON(prefix+"-h2-connection-ends.json", map[int]*h2ReadEnd{1: gatewayTestH2End(get), 2: gatewayTestH2End(get), 3: gatewayTestH2End(get)})
	row := record{Seq: 1, Conn: 3, ConnReq: 1, Kind: "http_request", Method: "GET", Target: "/backend-api/wham/accounts/check", Proto: "HTTP/2.0", Headers: []headerKV{{Name: ":method", Value: "GET"}}, Hop: "cli_bootstrap", TLS: hello, H2: &h2Observation{StreamID: 1, Settings: []h2Setting{{ID: 1, Value: 4096}}}}
	rows := []record{row}
	writeJSONL(prefix+".jsonl", rows)
	writeJSONL(filepath.Join(dir, scenario+".jsonl"), rows)
	routes := map[string]int{"GET /backend-api/codex/models": 2, "WS /backend-api/codex/responses": 1}
	hashes, err := gatewayH2Evidence(dir, scenario, rows, routes)
	require.NoError(t, err)
	require.Len(t, hashes.Ends, 64)
	require.Len(t, hashes.TLS, 64)
	meta := captureMetadata{Version: matrixCLI, TLSMode: "custom_ca_rustls_h2", GatewayMode: "passthrough", GatewayTransport: "go", GatewayConfigHash: fixtureSHA(nil)}
	obs := gatewayIngressObservation{Sequence: 1, AccountMode: meta.GatewayMode, ActualMode: meta.GatewayMode, ResolverTransport: "responses_websockets_v2"}
	proof := map[string]any{"scenario": scenario, "candidate_ingress_mode": meta.GatewayMode, "gateway_config_sha256": meta.GatewayConfigHash, "candidate_transport": "go", "service_routes": routes, "ingress_observations": []gatewayIngressObservation{obs}}
	writeJSON(filepath.Join(dir, scenario+"-provenance.json"), proof)
	require.ErrorContains(t, readGatewayModeEvidence(dir, scenario, meta), "sidecar hashes")
	proof["h2_sidecars_sha256"] = hashes
	writeJSON(filepath.Join(dir, scenario+"-provenance.json"), proof)
	for _, suffix := range []string{"-h2-connection-ends.json", "-tls-connections.json"} {
		path := prefix + suffix
		b, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, append(b, ' '), 0600))
		require.ErrorContains(t, readGatewayModeEvidence(dir, scenario, meta), "sidecar hashes")
		for _, bad := range [][]byte{append(append([]byte{}, b...), []byte("{}")...), []byte(`{"1":null,"1":null}`), []byte(`{"1":{}}`)} {
			require.NoError(t, os.WriteFile(path, bad, 0600))
			_, err := gatewayH2Evidence(dir, scenario, rows, routes)
			require.Error(t, err)
		}
		require.NoError(t, os.Remove(path))
		require.ErrorIs(t, readGatewayModeEvidence(dir, scenario, meta), os.ErrNotExist)
		require.NoError(t, os.WriteFile(path, b, 0600))
	}
}
