//go:build linux

package main

import (
	"errors"
	"regexp"
	"strconv"
	"strings"
)

// rust-v0.180.0 codex-rs/{core/src/statsig.rs,backend-client/src/client/statsig.rs}.
// The official exec process owns this feature lookup. Neither the sub2api
// account nor gateway token rotation initiates a second CLI lookup.
const statsigPath = "/backend-api/wham/statsig/bootstrap"

var (
	statsigInstallation = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	statsigPlatform     = regexp.MustCompile(`^[[:print:]]{1,128}$`)
	statsigLocale       = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._@-]{0,79}$`)
	statsigAgent        = regexp.MustCompile(`^codex_exec/0[.]180[.]0 \(([^();]+); ([a-zA-Z0-9_]+)\) xterm-256color(?: \(codex_exec; 0[.]180[.]0\))?$`)
)

func validateStatsig(r record, platform, trust string, refreshed bool) error {
	if err := validateRecord(r); err != nil {
		return err
	}
	if r.Kind != "http_request" || r.Method != "POST" || r.Target != statsigPath || r.NativeResponse != nil ||
		r.BodyText != "" || r.BodyEncoding != "" || r.BodyWireLen == 0 || r.BodyWireLen != len(r.BodyJSON) ||
		r.TLS == nil || r.TLS.ServerName != "<UPSTREAM>" || len(r.TLS.CipherSuites) == 0 || len(r.TLS.Extensions) == 0 {
		return errors.New("invalid Statsig request or TLS association")
	}
	headers := map[string]string{}
	for _, h := range r.Headers {
		key := strings.ToLower(h.Name)
		if _, dup := headers[key]; dup || key == "" || h.Value == "" {
			return errors.New("empty or repeated Statsig header")
		}
		headers[key] = h.Value
	}
	switch trust {
	case "system_roots_namespace":
		if r.Proto != "HTTP/1.1" || headers["host"] != "<UPSTREAM>" || headers[":authority"] != "" {
			return errors.New("unexpected Statsig HTTP/1.1 origin")
		}
		for name := range headers {
			if strings.HasPrefix(name, ":") {
				return errors.New("unexpected Statsig pseudo-header")
			}
		}
	case "custom_ca_rustls_h2":
		if r.Proto != "HTTP/2.0" || headers[":authority"] != "<UPSTREAM>" || headers["host"] != "" ||
			headers[":scheme"] != "https" || headers[":path"] != r.Target || headers[":method"] != r.Method {
			return errors.New("unexpected Statsig HTTP/2 origin")
		}
	default:
		return errors.New("unknown Statsig trust mode")
	}
	claims := map[string]any{"exp": 4102444800, "https://api.openai.com/auth": goldenAuthClaims()}
	if refreshed {
		claims["golden_refreshed"] = true
	}
	agent := statsigAgent.FindStringSubmatch(headers["user-agent"])
	if len(agent) != 3 || headers["content-type"] != "application/json" || headers["content-length"] != strconv.Itoa(r.BodyWireLen) ||
		headers["authorization"] != "Bearer "+fakeJWT(claims) || headers["chatgpt-account-id"] != "acct-golden" ||
		headers["content-encoding"] != "" || headers["transfer-encoding"] != "" || headers["upgrade"] != "" || headers["version"] != "" {
		return errors.New("invalid Statsig client headers")
	}
	if platform == "darwin" {
		if !(strings.HasPrefix(agent[1], "Mac OS ") || strings.HasPrefix(agent[1], "macOS ")) || (agent[2] != "arm64" && agent[2] != "aarch64" && agent[2] != "x86_64") {
			return errors.New("invalid Statsig macOS client")
		}
		platform = "macos"
	} else if platform != "linux" || strings.HasPrefix(agent[1], "Mac OS ") || strings.HasPrefix(agent[1], "macOS ") || agent[2] != "x86_64" {
		return errors.New("invalid Statsig Linux client")
	}
	v, err := nativeJSON(r.BodyJSON)
	obj, ok := v.(map[string]any)
	if err != nil || !ok || len(obj) != 8 || obj["target_app"] != "PUBLIC-EVERYTHING-LEAKS-codex-cli" ||
		obj["app_version"] != "0.180.0" || obj["window_type"] != "exec" || obj["brand_name"] != "codex" || obj["system_name"] != platform {
		return errors.New("invalid Statsig context")
	}
	installation, _ := obj["stable_id"].(string)
	system, _ := obj["system_version"].(string)
	locale, present := obj["locale"]
	language, _ := locale.(string)
	if !statsigInstallation.MatchString(installation) || !statsigPlatform.MatchString(system) || !strings.HasSuffix(agent[1], " "+system) || strings.TrimSpace(system) == "" || !present ||
		(locale != nil && !statsigLocale.MatchString(language)) {
		return errors.New("invalid Statsig targeting fields")
	}
	return nil
}

// Inspect the original chronological stream, before any gateway projection.
// Startup races with other non-business calls. Retain exact positions and
// enforce each lookup's relation to the authenticating refresh.
func statsigInventory(rows []record, platform, trust string, gateway, refreshCase bool) ([]int, error) {
	hop := ""
	if gateway {
		hop = "cli_bootstrap"
	}
	var positions []int
	var initial string
	var refresh bool
	for i, r := range rows {
		if r.Seq != i+1 {
			return nil, errors.New("unordered Statsig inventory")
		}
		path, _, _ := strings.Cut(r.Target, "?")
		switch path {
		case "/oauth/token":
			if !refreshCase || refresh || len(positions) != 1 || r.Method != "POST" || r.Kind != "http_request" || r.Target != path ||
				(gateway && r.Hop != "gateway_upstream") || (!gateway && r.Hop != "") {
				return nil, errors.New("unexpected refresh in Statsig inventory")
			}
			refresh = true
		case "/backend-api/codex/responses":
			if len(positions) == 0 {
				return nil, errors.New("business request before Statsig startup")
			}
		case statsigPath:
			post := refresh && !gateway
			if r.Hop != hop || (post && len(positions) != 1) || (!post && (refresh || len(positions) != 0)) {
				return nil, errors.New("wrong Statsig sender, count or order")
			}
			if err := validateStatsig(r, platform, trust, post); err != nil {
				return nil, err
			}
			if post && initial != string(r.BodyJSON) {
				return nil, errors.New("Statsig context changed within one launch")
			}
			initial = string(r.BodyJSON)
			positions = append(positions, r.Seq)
		}
	}
	want := 1
	if refreshCase && !gateway {
		want++
	}
	if refresh != refreshCase || len(positions) != want {
		return nil, errors.New("missing Statsig or refresh evidence")
	}
	return positions, nil
}
