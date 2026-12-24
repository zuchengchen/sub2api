//go:build linux

package main

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// compareMain implements `codexgolden compare`: it reports wire differences
// between a recorded baseline and a candidate recording. Dynamic IDs and clocks
// are normalized while preserving identity relationships, body values, header
// order, compression, and TLS ClientHello structure.
func compareMain(args []string) int {
	fs := flag.NewFlagSet("compare", flag.ExitOnError)
	golden := fs.String("golden", "", "baseline golden directory (required)")
	candidate := fs.String("candidate", "", "candidate golden directory (required)")
	verbose := fs.Bool("v", false, "also print records that match")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *golden == "" || *candidate == "" {
		fmt.Fprintln(os.Stderr, "compare: -golden and -candidate are required")
		return 2
	}
	baseInfo, baseErr := os.Stat(*golden)
	candInfo, candErr := os.Stat(*candidate)
	if baseErr != nil || candErr != nil || !baseInfo.IsDir() || !candInfo.IsDir() || os.SameFile(baseInfo, candInfo) {
		fmt.Fprintln(os.Stderr, "compare: inputs must be distinct, readable recording directories")
		return 2
	}
	baseMeta, err := readCaptureMetadata(*golden)
	if err != nil {
		fmt.Fprintln(os.Stderr, "compare: reference:", err)
		return 2
	}
	if baseMeta.Recorder != "backend/tools/codexgolden" {
		fmt.Fprintln(os.Stderr, "compare: baseline must be an official CLI capture")
		return 2
	}
	candidateMeta, err := readCaptureMetadata(*candidate)
	if err != nil {
		fmt.Fprintln(os.Stderr, "compare: candidate:", err)
		return 2
	}
	if err := candidateMeta.checkComparisonTarget(); err != nil {
		fmt.Fprintln(os.Stderr, "compare:", err)
		return 2
	}
	if err := compatibleCaptureMetadata(baseMeta, candidateMeta); err != nil {
		fmt.Fprintln(os.Stderr, "compare:", err)
		return 2
	}
	for _, dir := range []string{*golden, *candidate} {
		if err := validateScenarioFiles(dir); err != nil {
			fmt.Fprintln(os.Stderr, "compare:", err)
			return 2
		}
	}
	diffs := 0
	invalid := 0
	gatewayCapture := candidateMeta.Recorder == "backend/tools/codexgolden gateway"
	files, err := filepath.Glob(filepath.Join(*golden, "*.jsonl"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "compare:", err)
		return 2
	}
	if len(files) == 0 {
		fmt.Fprintln(os.Stderr, "compare: baseline has no scenario recordings")
		return 2
	}
	sort.Strings(files)
	candidateFiles, err := filepath.Glob(filepath.Join(*candidate, "*.jsonl"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "compare:", err)
		return 2
	}
	names := make(map[string]bool, len(files))
	for _, path := range files {
		names[filepath.Base(path)] = true
	}
	for _, path := range candidateFiles {
		if !names[filepath.Base(path)] {
			fmt.Fprintf(os.Stderr, "compare: unexpected candidate scenario %s\n", filepath.Base(path))
			invalid++
		}
	}
	for _, basePath := range files {
		name := filepath.Base(basePath)
		candPath := filepath.Join(*candidate, name)
		baseRecords, err := readScenarioMap(basePath, baseMeta.Version == matrixCLI)
		if err != nil {
			fmt.Fprintf(os.Stderr, "compare: %s: %v\n", name, err)
			invalid++
			continue
		}
		candRecords, err := readScenarioMap(candPath, candidateMeta.Version == matrixCLI)
		if err != nil {
			fmt.Fprintf(os.Stderr, "compare: %s: candidate missing/unreadable: %v\n", name, err)
			invalid++
			continue
		}
		if !gatewayCapture {
			for _, rec := range candRecords {
				if rec.Hop != "" {
					err = errors.New("gateway sender markers require valid gateway meta.json")
					break
				}
			}
			if err != nil {
				fmt.Fprintf(os.Stderr, "compare: %s: invalid gateway provenance: %v\n", name, err)
				invalid++
				continue
			}
		}
		if gatewayCapture {
			if err := readGatewayFingerprintEvidence(*candidate, strings.TrimSuffix(name, ".jsonl"), candidateMeta, candRecords); err != nil {
				fmt.Fprintln(os.Stderr, "compare: missing/invalid seeded full fingerprint evidence:", err)
				invalid++
				continue
			}
			if err := readGatewayModeEvidence(*candidate, strings.TrimSuffix(name, ".jsonl"), candidateMeta); err != nil {
				fmt.Fprintln(os.Stderr, "compare: missing/invalid gateway ingress evidence:", err)
				invalid++
				continue
			}
			if baseMeta.Version == matrixCLI {
				var positions [2][]int
				baseRecords, candRecords, positions, err = matrixStatsigInputs(name, baseMeta, candidateMeta, baseRecords, candRecords)
				if err != nil {
					fmt.Fprintf(os.Stderr, "compare: %s: invalid CLI Statsig inventory: %v\n", name, err)
					invalid++
					continue
				}
				fmt.Printf("%s: statsig_bootstrap reference count=%d seq=%v cli_bootstrap count=%d seq=%v gateway_upstream count=0\n", name, len(positions[0]), positions[0], len(positions[1]), positions[1])
			}
			baseRecords, candRecords, err = gatewayComparisonInputs(baseRecords, candRecords)
			if err != nil {
				fmt.Fprintf(os.Stderr, "compare: %s: invalid gateway provenance: %v\n", name, err)
				invalid++
				continue
			}
		}
		if err := validateCoreTransports(baseMeta, baseRecords); err != nil {
			fmt.Fprintln(os.Stderr, "compare: reference transport:", err)
			invalid++
			continue
		}
		if err := validateCoreTransports(candidateMeta, candRecords); err != nil {
			fmt.Fprintln(os.Stderr, "compare: candidate transport:", err)
			invalid++
			continue
		}
		if baseMeta.requiresReleaseChecks() || candidateMeta.requiresReleaseChecks() {
			for side, group := range []map[recordKey]record{baseRecords, candRecords} {
				rows := make([]record, 0, len(group))
				for _, row := range group {
					rows = append(rows, row)
				}
				if name == wsRefreshRecording {
					// The map loses request order. Bootstrap traffic is projected out,
					// so the remaining request sequence can legitimately contain gaps.
					sort.Slice(rows, func(i, j int) bool { return rows[i].Seq < rows[j].Seq })
					if err := validateWSUnauthorizedRefresh(rows); err != nil {
						fmt.Fprintf(os.Stderr, "compare: invalid %s WS refresh evidence: %v\n", []string{"reference", "candidate"}[side], err)
						invalid++
						continue
					}
				}
				if err := validateNativeContinuation(rows); err != nil {
					var difference *nativeContinuationDifference
					if side == 1 && errors.As(err, &difference) {
						fmt.Fprintln(os.Stderr, "compare: native continuation product difference:", err)
						diffs++
					} else {
						fmt.Fprintln(os.Stderr, "compare: invalid native response/continuation evidence:", err)
						invalid++
					}
				}
			}
		}
		baseWS, baseWSErr := readWSLifecycle(*golden, strings.TrimSuffix(name, ".jsonl"), baseRecords)
		candidateWS, candidateWSErr := readWSLifecycle(*candidate, strings.TrimSuffix(name, ".jsonl"), candRecords)
		if baseWSErr != nil || candidateWSErr != nil {
			fmt.Fprintf(os.Stderr, "compare: invalid WS lifecycle evidence: reference=%v candidate=%v\n", baseWSErr, candidateWSErr)
			invalid++
		} else if !reflect.DeepEqual(baseWS, candidateWS) {
			fmt.Fprintf(os.Stderr, "compare: %s: WS lifecycle differs\n", name)
			diffs++
		}
		if candidateMeta.isRustGateway() && baseMeta.TLSMode == "system_roots_namespace" {
			// Both Rust lanes without ALPN must match this scenario's observed
			// official rustls client. Keep every other request/connection property.
			baseRecords, err = releaseRustHTTPProjection(baseRecords)
			if err != nil {
				fmt.Fprintln(os.Stderr, "compare:", err)
				invalid++
				continue
			}
		}
		diffs += compareRecords(name, baseRecords, candRecords, *verbose)
	}
	for _, name := range []string{"tls_clienthellos.json", "tls_clienthellos_scenarios.json"} {
		base, err := readJSONFile(filepath.Join(*golden, name))
		if err != nil {
			fmt.Fprintf(os.Stderr, "compare: %s: baseline missing/unreadable: %v\n", name, err)
			invalid++
			continue
		}
		cand, err := readJSONFile(filepath.Join(*candidate, name))
		if err != nil {
			fmt.Fprintf(os.Stderr, "compare: %s: candidate missing/unreadable: %v\n", name, err)
			invalid++
			continue
		}
		if err := validateTLSRecording(base); err != nil {
			fmt.Fprintf(os.Stderr, "compare: %s: invalid baseline TLS recording: %v\n", name, err)
			invalid++
			continue
		}
		if err := validateTLSRecording(cand); err != nil {
			fmt.Fprintf(os.Stderr, "compare: %s: invalid candidate TLS recording: %v\n", name, err)
			invalid++
			continue
		}
		if candidateMeta.isRustGateway() && (baseMeta.TLSMode == "system_roots_namespace" || name == "tls_clienthellos.json") {
			base, err = releaseRustTLSShapes(base, cand, name == "tls_clienthellos.json")
			if err != nil {
				fmt.Fprintln(os.Stderr, "compare:", err)
				invalid++
				continue
			}
			fmt.Printf("%s: verified official HTTP OpenSSL to Rust rustls exception, HTTP/1.1 without ALPN\n", name)
		}
		if !tlsStructuresEqual(base, cand) {
			fmt.Fprintf(os.Stderr, "compare: %s: TLS ClientHello structure differs\n", name)
			diffs++
		} else if *verbose {
			fmt.Printf("%s: TLS ClientHello matches\n", name)
		}
	}
	if invalid > 0 {
		fmt.Fprintf(os.Stderr, "compare: %d invalid input(s); product comparison is incomplete\n", invalid)
		return 2
	}
	if diffs > 0 {
		fmt.Fprintf(os.Stderr, "compare: %d difference group(s)\n", diffs)
		return 1
	}
	fmt.Println("compare: no differences")
	return 0
}

func gatewayCoreTarget(target string) bool {
	path, _, _ := strings.Cut(target, "?")
	return path == "/backend-api/codex/models" || path == "/backend-api/codex/responses" || path == "/oauth/token"
}

// Keep the general driver allowlist unchanged. Only the validated 0.180.0
// release pair can project Statsig, with an explicit inventory on both sides.
func matrixStatsigInputs(scene string, base, candidate captureMetadata, direct, gateway map[recordKey]record) (map[recordKey]record, map[recordKey]record, [2][]int, error) {
	var positions [2][]int
	var result [2]map[recordKey]record
	if base.Version != matrixCLI || candidate.Version != matrixCLI || base.Commit != matrixCommit || candidate.Commit != matrixCommit ||
		base.Recorder != "backend/tools/codexgolden" || candidate.Recorder != "backend/tools/codexgolden gateway" || base.TLSMode != candidate.TLSMode {
		return nil, nil, positions, errors.New("wrong Statsig comparison target")
	}
	refresh := scene == "http_unauthorized_refresh.jsonl" || scene == wsRefreshRecording
	for i, records := range []map[recordKey]record{direct, gateway} {
		rows := make([]record, len(records))
		for key, r := range records {
			if key.Seq != r.Seq || key.Conn != r.Conn || r.Seq <= 0 || r.Seq > len(rows) || rows[r.Seq-1].Seq != 0 {
				return nil, nil, positions, errors.New("invalid Statsig request order")
			}
			rows[r.Seq-1] = r
		}
		ids, err := statsigInventory(rows, "linux", base.TLSMode, i == 1, refresh)
		if err != nil {
			return nil, nil, positions, fmt.Errorf("side %d: %w", i, err)
		}
		positions[i] = ids
		result[i] = make(map[recordKey]record, len(records)-len(ids))
		for key, r := range records {
			if r.Target != statsigPath {
				result[i][key] = r
			}
		}
		if len(result[i])+len(ids) != len(records) {
			return nil, nil, positions, errors.New("unaccounted Statsig record")
		}
	}
	return result[0], result[1], positions, nil
}

func gatewayDriverTarget(target string) bool {
	path, _, _ := strings.Cut(target, "?")
	return strings.HasPrefix(path, "/backend-api/ps/") || path == "/backend-api/plugins/featured" || path == "/backend-api/wham/accounts/check" || path == "/backend-api/wham/settings/user" || path == "/backend-api/codex/analytics-events/events"
}

// The test-driver CLI needs its own bootstrap services to reach response.create.
// Those direct loopback calls never enter sub2api and cannot establish product
// coverage (in particular, its AuthManager does not own gateway token refresh).
// Compare the official projection for the actual gateway paths, with ONE ID
// map across every gateway-owned endpoint. Keep all raw records and reject core
// bypasses; never drop an unexpected request sent by the gateway itself.
func gatewayComparisonInputs(reference, candidate map[recordKey]record) (map[recordKey]record, map[recordKey]record, error) {
	base := make(map[recordKey]record)
	for key, rec := range reference {
		if gatewayCoreTarget(rec.Target) || rec.Kind == "ws_message" {
			base[key] = rec
		} else if !gatewayDriverTarget(rec.Target) {
			return nil, nil, fmt.Errorf("unknown reference endpoint %s", rec.Target)
		}
	}
	actual := make(map[recordKey]record)
	for key, rec := range candidate {
		switch rec.Hop {
		case "gateway_upstream":
			actual[key] = rec
		case "cli_bootstrap":
			if gatewayCoreTarget(rec.Target) || rec.Kind == "ws_message" {
				return nil, nil, errors.New("core traffic bypassed the gateway")
			}
			if !gatewayDriverTarget(rec.Target) {
				return nil, nil, fmt.Errorf("unknown test-driver endpoint %s", rec.Target)
			}
		default:
			return nil, nil, fmt.Errorf("missing/unknown sender for record %d", rec.Seq)
		}
	}
	if len(base) == 0 || len(actual) == 0 {
		return nil, nil, errors.New("empty gateway comparison projection")
	}
	return base, actual, nil
}

type recordKey struct {
	Conn int
	Seq  int
}

func readRecordMap(path string) (map[recordKey]record, error) {
	return readScenarioMap(path, false)
}

func readScenarioMap(path string, ordered bool) (map[recordKey]record, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	out := map[recordKey]record{}
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 1<<20), 16<<20)
	for scanner.Scan() {
		if ordered {
			if _, err := nativeJSON(scanner.Bytes()); err != nil {
				return nil, errors.New("invalid matrix JSONL record")
			}
		}
		var rec record
		if err := json.Unmarshal(scanner.Bytes(), &rec); err != nil {
			return nil, err
		}
		if ordered && rec.Seq != len(out)+1 {
			return nil, errors.New("matrix record sequence does not match JSONL order")
		}
		if err := validateRecord(rec); err != nil {
			return nil, fmt.Errorf("record %d: %w", len(out)+1, err)
		}
		key := recordKey{Conn: rec.Conn, Seq: rec.Seq}
		if _, exists := out[key]; exists {
			return nil, fmt.Errorf("duplicate record conn=%d seq=%d", rec.Conn, rec.Seq)
		}
		out[key] = rec
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("empty recording")
	}
	return out, nil
}

func validateRecord(rec record) error {
	if rec.Seq <= 0 || rec.Conn <= 0 || rec.ConnReq < 0 || rec.BodyWireLen < 0 {
		return errors.New("invalid sequence, connection, request index or wire length")
	}
	switch rec.Kind {
	case "http_request", "ws_handshake":
		if rec.ConnReq == 0 || rec.Method == "" || rec.Target == "" || rec.Proto == "" || len(rec.Headers) == 0 || rec.Frame != nil {
			return errors.New("incomplete HTTP request/handshake")
		}
	case "ws_message":
		if rec.Frame == nil || rec.Frame.Fragments <= 0 || rec.Frame.WireLen <= 0 || len(rec.BodyJSON) == 0 || string(rec.BodyJSON) == "null" {
			return errors.New("incomplete WebSocket message")
		}
	default:
		return fmt.Errorf("unknown record kind %q", rec.Kind)
	}
	if rec.Proto == "HTTP/2.0" {
		if rec.Kind != "http_request" || rec.H2 == nil || rec.H2.StreamID == 0 || rec.H2.StreamID%2 == 0 || len(rec.H2.Settings) == 0 {
			return errors.New("incomplete real HTTP/2 observation")
		}
	} else if rec.H2 != nil {
		return errors.New("HTTP/2 observation attached to a non-HTTP/2 record")
	}
	if len(rec.BodyJSON) > 0 {
		var body map[string]any
		if err := json.Unmarshal(rec.BodyJSON, &body); err != nil || body == nil {
			return errors.New("request JSON must be an object")
		}
	}
	for _, header := range rec.Headers {
		switch strings.ToLower(header.Name) {
		case "content-length":
			length, err := strconv.Atoi(header.Value)
			if err != nil || length != rec.BodyWireLen {
				return errors.New("Content-Length disagrees with recorded wire body length")
			}
		case "sec-websocket-key":
			key, err := base64.StdEncoding.DecodeString(header.Value)
			if err != nil || len(key) != 16 {
				return errors.New("invalid WebSocket nonce")
			}
		}
	}
	return nil
}

func validateTLSRecording(value any) error {
	rows, ok := value.([]any)
	if !ok || len(rows) == 0 {
		return errors.New("empty or invalid TLS recording")
	}
	for i, row := range rows {
		fields, ok := row.(map[string]any)
		if !ok {
			return fmt.Errorf("TLS record %d is not an object", i)
		}
		for _, key := range []string{"lane", "record_version", "legacy_version", "session_id_len", "cipher_suites", "compression_methods", "extensions", "status_request"} {
			if _, ok := fields[key]; !ok {
				return fmt.Errorf("TLS record %d missing %s", i, key)
			}
		}
		var hello clientHello
		if err := json.Unmarshal(mustJSON(fields), &hello); err != nil {
			return err
		}
		if (hello.Lane != "openssl" && hello.Lane != "rustls") || hello.RecordVersion == 0 || hello.LegacyVersion == 0 || len(hello.CipherSuites) == 0 || len(hello.Compression) == 0 || len(hello.Extensions) == 0 {
			return fmt.Errorf("TLS record %d has an incomplete ClientHello", i)
		}
	}
	return nil
}

const wsRefreshRecording = "ws_unauthorized_refresh.jsonl"

func compareRecords(file string, base, cand map[recordKey]record, verbose bool) int {
	a, b := normalizedRecordGroups(file, base), normalizedRecordGroups(file, cand)
	diffs := 0
	for key, values := range a {
		if string(mustJSON(values)) != string(mustJSON(b[key])) {
			fmt.Fprintf(os.Stderr, "compare: %s %s: %s\n", file, key, firstJSONDifference(values, b[key]))
			diffs++
		} else if verbose {
			fmt.Printf("%s %s: %d requests match\n", file, key, len(values))
		}
	}
	for key := range b {
		if _, ok := a[key]; !ok {
			fmt.Fprintf(os.Stderr, "compare: %s %s: extra request group\n", file, key)
			diffs++
		}
	}
	return diffs
}

func bodyTopLevelKeys(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil
	}
	keys := make([]string, 0, 16)
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return keys
		}
		s, _ := key.(string)
		keys = append(keys, s)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return keys
		}
	}
	return keys
}

func readJSONFile(path string) (any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return nil, err
	}
	return value, nil
}

func mustJSON(value any) []byte {
	data, err := json.Marshal(value)
	if err != nil {
		panic(fmt.Errorf("cannot encode comparison value: %w", err))
	}
	return data
}

// Scope the explicit system-root backend change to HTTP. The reference must
// independently contain both implementations. The worker must match the
// original rustls handshake, including extension membership and ordering
// rules; no cipher, extension or protocol is silently discarded.
func releaseRustHTTPProjection(rows map[recordKey]record) (map[recordKey]record, error) {
	var websocket *clientHello
	for _, r := range rows {
		if r.Kind != "ws_handshake" {
			continue
		}
		if r.TLS == nil || r.TLS.Lane != "rustls" || len(r.TLS.ALPN) != 0 || websocket != nil && websocket.fingerprintKey() != r.TLS.fingerprintKey() {
			return nil, errors.New("inconsistent official WebSocket TLS evidence")
		}
		websocket = r.TLS
	}
	if websocket == nil {
		return nil, errors.New("missing reference WebSocket TLS")
	}
	out := make(map[recordKey]record, len(rows))
	n := 0
	for k, r := range rows {
		if r.Kind == "http_request" {
			if r.TLS == nil || r.TLS.Lane != "openssl" || len(r.TLS.ALPN) != 0 || r.TLS.ServerName != websocket.ServerName || r.Proto != "HTTP/1.1" {
				return nil, errors.New("invalid original system HTTP TLS")
			}
			r.TLS = websocket
			n++
		}
		out[k] = r
	}
	if n == 0 {
		return nil, errors.New("missing official system HTTP lane")
	}
	return out, nil
}

func releaseRustTLSShapes(reference, candidate any, probe bool) (any, error) {
	var shapes []any
	bad := errors.New("missing or unexpected release TLS lane")
	for i, group := range []any{reference, candidate} {
		if validateTLSRecording(group) != nil {
			return nil, bad
		}
		native, secure := 0, 0
		for _, value := range group.([]any) {
			row := value.(map[string]any)
			count, ok := row["observed_connections"].(float64)
			if !ok || count < 1 || float64(int(count)) != count || row["alpn"] != nil {
				return nil, bad
			}
			switch row["lane"] {
			case "openssl":
				native += int(count)
			case "rustls":
				secure += int(count)
				if i == 0 {
					shapes = append(shapes, value)
				}
			default:
				return nil, bad
			}
		}
		if secure == 0 || i == 0 && native == 0 || i == 1 && (native > 0 || probe && secure != 2) {
			return nil, bad
		}
	}
	return shapes, nil
}
