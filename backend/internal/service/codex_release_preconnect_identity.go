package service

import (
	"net/http"
	"regexp"
)

// Scope this speculative handshake hint to the pinned official exec shape.
// Do not reuse this predicate for authorization, generic identity preservation,
// the source-build version exception, authentication or minimum-version policy.
var codexPreconnectExecUA = regexp.MustCompile(`^codex_exec/(0[.]177[.]3|0[.]180[.]0) \([^();]+; [a-zA-Z0-9_+-]+\) xterm-256color \(codex_exec; (0[.]177[.]3|0[.]180[.]0)\)$`)

func codexReleasePreconnectIdentity(h http.Header) bool {
	if len(h.Values("Version")) != 1 ||
		len(h.Values("Originator")) != 1 || h.Get("Originator") != "codex_exec" ||
		len(h.Values("User-Agent")) != 1 {
		return false
	}
	ua := h.Get("User-Agent")
	if len(ua) > 512 {
		return false
	}
	for i := range len(ua) {
		if ua[i] < 0x20 || ua[i] > 0x7e {
			return false
		}
	}
	parts := codexPreconnectExecUA.FindStringSubmatch(ua)
	return len(parts) == 3 && parts[1] == h.Get("Version") && parts[1] == parts[2]
}
