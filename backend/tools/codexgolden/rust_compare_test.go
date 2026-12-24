//go:build linux

package main

import (
	"encoding/json"
	"testing"
)

func TestReleaseRustHTTPProjectionRequiresPairedOfficialLanes(t *testing.T) {
	httpKey, wsKey := recordKey{1, 1}, recordKey{2, 2}
	rows := func() map[recordKey]record {
		return map[recordKey]record{
			httpKey: {Kind: "http_request", Proto: "HTTP/1.1", TLS: &clientHello{Lane: "openssl", ServerName: "fixture"}},
			wsKey:   {Kind: "ws_handshake", Proto: "HTTP/1.1", TLS: &clientHello{Lane: "rustls", ServerName: "fixture", Extensions: []uint16{10, 11}}},
		}
	}
	in := rows()
	in[recordKey{3, 3}] = record{Kind: "ws_handshake", Proto: "HTTP/1.1", TLS: &clientHello{Lane: "rustls", ServerName: "fixture", Extensions: []uint16{11, 10}}}
	out, err := releaseRustHTTPProjection(in)
	if err != nil || len(out) != len(in) || in[httpKey].TLS.Lane != "openssl" || out[httpKey].TLS.fingerprintKey() != in[wsKey].TLS.fingerprintKey() {
		t.Fatal("invalid projection", err)
	}
	for name, edit := range map[string]func(map[recordKey]record){
		"absent http": func(r map[recordKey]record) { delete(r, httpKey) },
		"absent ws":   func(r map[recordKey]record) { delete(r, wsKey) },
		"wrong host":  func(r map[recordKey]record) { r[httpKey].TLS.ServerName = "different" },
		"wrong lane":  func(r map[recordKey]record) { r[httpKey].TLS.Lane = "rustls" },
		"h2":          func(r map[recordKey]record) { v := r[httpKey]; v.Proto = "HTTP/2.0"; r[httpKey] = v },
		"alpn":        func(r map[recordKey]record) { r[wsKey].TLS.ALPN = []string{"h2"} },
		"inconsistent ws": func(r map[recordKey]record) {
			r[recordKey{3, 3}] = record{Kind: "ws_handshake", TLS: &clientHello{Lane: "rustls", ServerName: "fixture", Extensions: []uint16{10}}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := rows()
			edit(r)
			if _, err := releaseRustHTTPProjection(r); err == nil {
				t.Fatal("invalid reference accepted")
			}
		})
	}
}

func TestReleaseRustNativeTLSRequiresBothWorkerConnections(t *testing.T) {
	shape := func(lane string, n float64) map[string]any {
		var row map[string]any
		if err := json.Unmarshal(mustJSON(clientHello{Lane: lane, RecordVersion: 769, LegacyVersion: 771, CipherSuites: []uint16{1}, Compression: []uint8{0}, Extensions: []uint16{1, 2}}), &row); err != nil {
			t.Fatal(err)
		}
		row["observed_connections"] = n
		return row
	}
	base := []any{shape("openssl", 7), shape("rustls", 1)}
	candidate := []any{shape("rustls", 2)}
	got, err := releaseRustTLSShapes(base, candidate, true)
	if err != nil || !tlsStructuresEqual(got, candidate) {
		t.Fatal("paired proof failed", err)
	}
	badALPN := shape("rustls", 2)
	badALPN["alpn"] = []any{"h2"}
	for _, invalid := range []any{nil, []any{}, []any{badALPN}, []any{shape("rustls", 1)}, []any{shape("rustls", 1.5)}, []any{shape("rustls", 3)}, []any{shape("openssl", 1), shape("rustls", 1)}} {
		if _, err := releaseRustTLSShapes(base, invalid, true); err == nil {
			t.Fatal("accepted invalid worker proof")
		}
	}
	if _, err := releaseRustTLSShapes(candidate, candidate, true); err == nil {
		t.Fatal("accepted single lane as reference")
	}
}
