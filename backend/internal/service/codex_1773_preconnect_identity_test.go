//go:build unit

package service

import (
	"net/http"
	"strings"
	"testing"
)

func TestCodex1773PreconnectReleaseIdentity(t *testing.T) {
	const ua = "codex_exec/0.177.3 (Ubuntu 26.4.0; x86_64) xterm-256color (codex_exec; 0.177.3)"
	h := http.Header{"User-Agent": {ua}, "Originator": {"codex_exec"}, "Version": {"0.177.3"}}
	if !codexReleasePreconnectIdentity(h) {
		t.Fatal("rejected official synthetic fixture identity")
	}
	for key, values := range h {
		missing := h.Clone()
		missing.Del(key)
		duplicate := h.Clone()
		duplicate.Add(key, values[0])
		if codexReleasePreconnectIdentity(missing) || codexReleasePreconnectIdentity(duplicate) {
			t.Fatal(key)
		}
	}
	for _, value := range []string{ua + " ", ua + "\r\n", ua + "\\", strings.Replace(ua, "Ubuntu", "Linux\n", 1), strings.Replace(ua, "0.177.3", "0.0.0", 1), strings.Replace(ua, "; 0.177.3", "; 0.166.0", 1), strings.Replace(ua, "codex_exec", "codex_agent", 1), strings.Replace(ua, "Ubuntu", strings.Repeat("a", 512), 1)} {
		changed := h.Clone()
		changed.Set("User-Agent", value)
		if codexReleasePreconnectIdentity(changed) {
			t.Fatal("accepted malformed identity")
		}
	}
	for _, version := range []string{"0.0.0", "0.166.0", "0.177.3-beta", "0.177.3 ", "0.177.30", ""} {
		changed := h.Clone()
		changed.Set("Version", version)
		if codexReleasePreconnectIdentity(changed) {
			t.Fatal("accepted version drift")
		}
	}
}
