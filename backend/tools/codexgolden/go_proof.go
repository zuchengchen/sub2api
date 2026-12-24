//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
)

// The Go client is part of the gateway process. Require that exact executable
// to own the client socket of every CONNECT tunnel, including the deliberately
// interrupted native probes. A similar TLS implementation is not route proof.
type goProof struct {
	Contract   string                `json:"contract"`
	Scenario   string                `json:"scenario"`
	Mode       string                `json:"candidate_ingress_mode"`
	Trust      string                `json:"tls_mode"`
	Gateway    int                   `json:"gateway_pid"`
	Executable string                `json:"gateway_sha256"`
	Raw        string                `json:"raw_sha256"`
	Started    int64                 `json:"started_ns"`
	Completed  int64                 `json:"drained_ns"`
	Sockets    []rustSocketEvidence  `json:"tunnels"`
	Before     codextransport.Status `json:"before"`
	After      codextransport.Status `json:"after"`
}

func startGoProof(peer *rustPeer, name, mode string) goProof {
	return goProof{Contract: "go_gateway_v1", Scenario: name, Mode: mode, Trust: recorderTLSMode(), Gateway: peer.pid,
		Executable: peer.digest, Started: time.Now().UnixNano(), Before: codextransport.Snapshot(context.Background())}
}

func goProofSource(dir, name string) string {
	if name == "native" {
		return filepath.Join(dir, "tls_clienthellos.json")
	}
	return filepath.Join(dir, "raw", name+".jsonl")
}

func (p goProof) complete(dir string, w *rustTunnelWitness, rows []record) error {
	ids := map[int]bool{}
	if p.Scenario == "native" {
		ids[1], ids[2] = true, true
	}
	for _, r := range rows {
		if r.Hop == "gateway_upstream" {
			ids[r.Conn] = true
		}
	}
	sockets, err := w.finish(ids)
	if err != nil {
		return err
	}
	p.Sockets = sockets
	p.After = codextransport.Snapshot(context.Background())
	p.Completed = time.Now().UnixNano()
	p.Raw, err = fixtureFileSHA(goProofSource(dir, p.Scenario))
	if err != nil {
		return err
	}
	if err = p.validate(rows); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(dir, p.Scenario+"-go.json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	return errors.Join(json.NewEncoder(f).Encode(p), f.Close())
}

func (p goProof) validate(rows []record) error {
	if p.Contract != "go_gateway_v1" || p.Gateway <= 0 || p.Started <= 0 || p.Completed <= p.Started || len(p.Executable) != 64 ||
		len(p.Raw) != 64 || validateGatewayIngressMode(p.Mode) != nil || (p.Trust != "system_roots_namespace" && p.Trust != "custom_ca_rustls_h2") {
		return errors.New("invalid Go provenance")
	}
	if err := validateTunnelOwners(p.Sockets, p.Gateway, p.Executable); err != nil {
		return err
	}
	for _, s := range []codextransport.Status{p.Before, p.After} {
		if s.Mode != "off" || s.Healthy || s.Build != "" || s.Protocol != "" || "codex-cli "+s.Version != matrixCLI || s.Degraded ||
			s.InFlight != 0 || s.Fallback != 0 || s.Blocked != 0 || s.StreamErrors != 0 || s.SocketUnavailable != 0 || s.BeforeSend != 0 ||
			s.HTTP.RustAttempts != 0 || s.WS.RustAttempts != 0 || s.HTTP.RustResponses != 0 || s.WS.RustResponses != 0 ||
			s.HTTP.TransportErrors != 0 || s.WS.TransportErrors != 0 || s.WS.RustWrites != 0 {
			return errors.New("Go capture used another transport or attempted fallback")
		}
	}
	a, b := p.After, p.Before
	if p.Scenario == "native" {
		if len(rows) != 0 || len(p.Sockets) != 2 || p.Sockets[0].Connection+p.Sockets[1].Connection != 3 ||
			a.HTTP.GoAttempts != b.HTTP.GoAttempts+1 || a.WS.GoAttempts != b.WS.GoAttempts+1 {
			return errors.New("missing Go-native HTTP or WS probe")
		}
		return nil
	}
	sockets := map[int]string{}
	for _, s := range p.Sockets {
		sockets[s.Connection] = s.Authority
	}
	var httpCount, wsCount uint64
	used := map[int]bool{}
	for _, r := range rows {
		if r.Hop != "gateway_upstream" {
			continue
		}
		if r.TLS == nil || sockets[r.Conn] != r.TLS.ServerName+":443" {
			return errors.New("missing Go tunnel/TLS association")
		}
		switch r.Kind {
		case "http_request":
			httpCount++
		case "ws_handshake":
			wsCount++
		case "ws_message":
			continue
		default:
			return errors.New("unexpected Go request kind")
		}
		used[r.Conn] = true
	}
	if len(used) != len(sockets) || httpCount < 2 || wsCount == 0 ||
		a.HTTP.GoAttempts != b.HTTP.GoAttempts+httpCount || a.WS.GoAttempts != b.WS.GoAttempts+wsCount {
		return errors.New("Go counts disagree with real upstream")
	}
	return nil
}

func readGoProof(dir, name string, meta captureMetadata) (goProof, error) {
	var p goProof
	data, err := os.ReadFile(filepath.Join(dir, name+"-go.json"))
	if err != nil {
		return p, err
	}
	if len(data) > 4<<20 || fixtureSHA(data) != meta.GoEvidenceHashes[name] || rustDecode(data, &p) != nil ||
		!bytes.Equal(data, append(mustJSON(p), '\n')) || p.Scenario != name || p.Mode != meta.GatewayMode || p.Trust != meta.TLSMode || p.Executable != meta.GatewayBinaryHash {
		return p, errors.New("invalid or incomplete Go proof")
	}
	sha, err := fixtureFileSHA(goProofSource(dir, name))
	if err != nil || p.Raw != sha {
		return p, errors.New("Go proof does not match raw capture")
	}
	return p, nil
}

func validateRecordedGo(dir, name string, meta captureMetadata) error {
	native, err := readGoProof(dir, "native", meta)
	if err != nil {
		return err
	}
	if err = native.validate(nil); err != nil {
		return err
	}
	p, err := readGoProof(dir, name, meta)
	if err != nil {
		return err
	}
	if p.Gateway != native.Gateway || p.Started < native.Completed {
		return errors.New("stale Go capture or wrong process")
	}
	raw, err := readRecordMap(goProofSource(dir, name))
	if err != nil {
		return err
	}
	rows := make([]record, 0, len(raw))
	for _, r := range raw {
		rows = append(rows, r)
	}
	return p.validate(rows)
}
