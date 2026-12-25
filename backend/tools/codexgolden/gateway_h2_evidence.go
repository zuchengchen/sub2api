//go:build linux

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"

	"golang.org/x/net/http2"
)

// Both sidecars are needed: the fixture terminates TLS for the CLI as well
// as for the gateway. The per-scenario provenance binds their exact bytes.
type gatewayH2Hashes struct {
	Ends string `json:"h2_connection_ends"`
	TLS  string `json:"tls_connections"`
}

func readGatewaySidecar(path string, dst any) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	// Reject duplicate names, trailing content and absent zero-valued fields.
	original, err := nativeJSON(b)
	if err != nil || json.Unmarshal(b, dst) != nil {
		return "", fmt.Errorf("invalid %s", filepath.Base(path))
	}
	decoded, err := nativeJSON(mustJSON(dst))
	if err != nil || !reflect.DeepEqual(original, decoded) {
		return "", fmt.Errorf("incomplete or unknown fields in %s", filepath.Base(path))
	}
	return fixtureSHA(b), nil
}

func gatewayH2Evidence(dir, scenario string, normalized []record, routes map[string]int) (gatewayH2Hashes, error) {
	prefix := filepath.Join(dir, "raw", scenario)
	var hashes gatewayH2Hashes
	var ends map[int]*h2ReadEnd
	var hellos map[int]*clientHello
	var err error
	if hashes.Ends, err = readGatewaySidecar(prefix+"-h2-connection-ends.json", &ends); err != nil {
		return hashes, err
	}
	if hashes.TLS, err = readGatewaySidecar(prefix+"-tls-connections.json", &hellos); err != nil {
		return hashes, err
	}
	raw, err := readScenarioMap(prefix+".jsonl", true)
	if err != nil {
		return hashes, err
	}
	return hashes, validateGatewayH2(scenario, ends, hellos, raw, normalized, routes)
}

func validateGatewayH2(scenario string, ends map[int]*h2ReadEnd, hellos map[int]*clientHello, raw map[recordKey]record, normalized []record, routes map[string]int) error {
	// Only an exact, unique raw/normalized pair can identify a driver stream.
	mapped := map[nativeH2Key]record{}
	for _, n := range normalized {
		key := recordKey{n.Conn, n.Seq}
		r, ok := raw[key]
		if !ok || (r.H2 == nil) != (n.H2 == nil) {
			return errors.New("inconsistent HTTP/2 record inventory")
		}
		if r.H2 == nil {
			if n.Proto == "HTTP/2.0" || r.Proto == "HTTP/2.0" {
				return errors.New("missing HTTP/2 observation")
			}
			continue
		}
		k := nativeH2Key{r.Conn, r.H2.StreamID}
		hello := hellos[r.Conn]
		if _, dup := mapped[k]; dup || hello == nil || r.TLS == nil || r.TLS.ServerName != hello.ServerName ||
			r.Kind != "http_request" || r.Proto != "HTTP/2.0" || n.Kind != r.Kind || n.Proto != r.Proto ||
			n.ConnReq != r.ConnReq || n.Hop != r.Hop || n.Method != r.Method || n.Target != r.Target || n.H2.StreamID != k.stream ||
			(r.Hop != "cli_bootstrap" && r.Hop != "gateway_upstream") || (r.Hop == "cli_bootstrap") != (hello.ServerName == "localhost") {
			return fmt.Errorf("invalid HTTP/2 binding conn=%d stream=%d", k.conn, k.stream)
		}
		mapped[k] = r
	}
	if len(raw) != len(normalized) || len(mapped) == 0 {
		return errors.New("incomplete HTTP/2 records")
	}
	// The custom-CA fixture selects h2 whenever offered. Include idle
	// connections, even if no request ever reached a handler.
	for conn, hello := range hellos {
		if conn <= 0 || hello == nil || slices.Contains(hello.ALPN, "h2") != (ends[conn] != nil) {
			return fmt.Errorf("inconsistent HTTP/2 connection inventory conn=%d", conn)
		}
	}
	var empty, withBody int
	for conn, end := range ends {
		if hellos[conn] == nil || end == nil {
			return fmt.Errorf("missing HTTP/2 connection evidence conn=%d", conn)
		}
		streams, err := gatewayH2Streams(end)
		if err != nil {
			return fmt.Errorf("HTTP/2 conn=%d: %w", conn, err)
		}
		for id, state := range streams {
			k := nativeH2Key{conn, id}
			row, found := mapped[k]
			if found && row.ConnReq != state.requestIndex {
				return fmt.Errorf("wrong HTTP/2 request index conn=%d stream=%d", conn, id)
			}
			if state.cancelled && !(found && state.body && row.Hop == "cli_bootstrap" && row.Method == "POST" &&
				(row.Target == statsigPath || row.Target == "/backend-api/codex/analytics-events/events")) {
				return fmt.Errorf("unexpected HTTP/2 RST_STREAM conn=%d stream=%d", conn, id)
			}
			if found {
				delete(mapped, k)
				continue
			}
			// routeGatewayRequest forwards core CLI requests before f.add.
			// Their inbound streams have no JSONL rows. Reconcile the entire
			// inventory, without inferring an individual URL from frame size.
			if hellos[conn].ServerName != "localhost" {
				return fmt.Errorf("unmapped upstream HTTP/2 conn=%d stream=%d", conn, id)
			}
			if state.body {
				withBody++
			} else {
				empty++
			}
		}
	}
	wantPOST := map[string]int{"http_fallback_tool_loop": 2, "http_unauthorized_refresh": 1}[scenario]
	if len(mapped) != 0 || empty != 2 || withBody != wantPOST ||
		empty != routes["GET /backend-api/codex/models"] || withBody != routes["POST /backend-api/codex/responses"] {
		return fmt.Errorf("HTTP/2 inventory mismatch: missing=%d ingress empty=%d with_body=%d", len(mapped), empty, withBody)
	}
	return nil
}

type gatewayH2Stream struct {
	requestIndex           int
	body, ended, cancelled bool
}

func gatewayH2Streams(end *h2ReadEnd) (map[uint32]gatewayH2Stream, error) {
	idle := end.Phase == "preface" && len(end.Frames) == 0 && end.CleanPeerClose
	if (!idle && end.Phase != "frame") || end.PartialBytes != 0 || len(end.PendingStreams) != 0 ||
		end.FrameTraceVersion != h2FrameTraceVersion || end.FrameDirection != "client_to_fixture" ||
		end.FrameTraceLimit != maxH2FrameTraceFrames || end.FrameTraceOverflow || end.Frames == nil ||
		len(end.Frames) > end.FrameTraceLimit || end.CompletedFrames != len(end.Frames) {
		return nil, errors.New("incomplete HTTP/2 trace")
	}
	streams := map[uint32]gatewayH2Stream{}
	var latest, continuation uint32
	for i, f := range end.Frames {
		kind := http2.FrameType(f.Type)
		if f.Index != i+1 || f.TypeName != h2FrameTypeName(f.Type) || f.StreamID >= 1<<31 || f.Length >= 1<<24 ||
			(f.ErrorCode != nil) != (kind == http2.FrameRSTStream || kind == http2.FrameGoAway) ||
			(continuation != 0 && (kind != http2.FrameContinuation || f.StreamID != continuation)) {
			return nil, fmt.Errorf("inconsistent frame %d", i+1)
		}
		id := f.StreamID
		s, seen := streams[id]
		switch kind {
		case http2.FrameContinuation:
			if continuation == 0 {
				return nil, errors.New("orphan CONTINUATION")
			}
			if http2.Flags(f.Flags).Has(http2.FlagContinuationEndHeaders) {
				continuation = 0
			}
			continue
		case http2.FrameGoAway:
			if id != 0 || f.Length < 8 || f.LastStreamID == nil || f.ErrorCode == nil || *f.ErrorCode != 0 {
				return nil, errors.New("invalid or failed GOAWAY")
			}
			continue
		case http2.FrameRSTStream:
			// Request END_STREAM does not prove receipt of the response.
			if !s.ended || s.cancelled || f.Length != 4 || f.ErrorCode == nil || *f.ErrorCode != uint32(http2.ErrCodeCancel) {
				return nil, fmt.Errorf("unexpected RST_STREAM stream=%d", id)
			}
			s.cancelled = true
		case http2.FrameHeaders, http2.FrameData:
			if id%2 == 0 || s.ended || (!seen && (kind != http2.FrameHeaders || id <= latest)) {
				return nil, fmt.Errorf("invalid request frame stream=%d", id)
			}
			if !seen {
				s.requestIndex = len(streams) + 1
				latest = id
			}
			if kind == http2.FrameHeaders && !http2.Flags(f.Flags).Has(http2.FlagHeadersEndHeaders) {
				continuation = id
			}
			s.body = s.body || (kind == http2.FrameData && f.Length > 0)
			s.ended = f.Flags&1 != 0
		default:
			continue
		}
		streams[id] = s
	}
	if continuation != 0 {
		return nil, errors.New("unfinished header block")
	}
	for id, s := range streams {
		if !s.ended {
			return nil, fmt.Errorf("unfinished request stream=%d", id)
		}
	}
	return streams, nil
}
