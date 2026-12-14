package codexwire

import (
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestGolden_CodexResponseExclusionsWireOrder(t *testing.T) {
	const path = "/backend-api/codex/responses"
	for _, stream := range []string{"delta.sequence_number,reasoning.added.encrypted_content", "", "delta.sequence_number"} {
		want := []HeaderKV{
			{Name: "version", Value: "0.0.0"},
			{Name: "x-codex-exclude-stream-fields", Value: stream},
			{Name: "x-codex-exclude", Value: "tools,usage.attribution"},
			{Name: "x-codex-beta-features", Value: "remote_compaction_v2"},
		}
		h := make(http.Header)
		for i := len(want) - 1; i >= 0; i-- {
			h.Set(want[i].Name, want[i].Value)
		}
		h.Set("session-id", "")
		httpFields := OrderCodexHTTPHeadersForPath(path, h)
		wsFields, extra := SplitCodexWSHeaders(h)
		if len(extra) != 0 || !reflect.DeepEqual(httpFields, want) || !reflect.DeepEqual(wsFields, want) {
			t.Fatal("unexpected Codex exclusion order or value")
		}
		decoded := decodeAll(t, encodeBlock(t, nil, http.MethodPost, path, httpFields))
		if len(decoded) != 4+len(want) {
			t.Fatal("unexpected HTTP/2 field count")
		}
		wire, _, err := BuildWSUpgradeRequest("wss://example.com"+path, wsFields, "")
		if err != nil {
			t.Fatal(err)
		}
		var lines strings.Builder
		for i, field := range want {
			lines.WriteString(field.Name + ": " + field.Value + "\r\n")
			if got := decoded[i+4]; got.Name != field.Name || got.Value != field.Value {
				t.Fatal("changed HTTP/2 exclusion")
			}
		}
		if !strings.Contains(string(wire), lines.String()) {
			t.Fatal("wrong WS upgrade order")
		}
	}
}
