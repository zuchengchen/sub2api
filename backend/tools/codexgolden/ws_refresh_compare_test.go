//go:build linux

package main

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCompareWSRefreshGatewayProjection(t *testing.T) {
	project := func(t *testing.T, rows []record, gateway bool) map[recordKey]record {
		t.Helper()
		out := make(map[recordKey]record)
		for _, r := range rows {
			if gateway {
				r.Hop = "gateway_upstream"
				if gatewayDriverTarget(r.Target) {
					r.Hop = "cli_bootstrap"
				}
				// Independent captures have different clocks, connection IDs
				// and sequence gaps from interleaved driver activity.
				r.Seq *= 3
				r.Conn += 20
				if e := r.NativeResponse; e != nil {
					e.Conn, e.RequestSeq = r.Conn, r.Seq
					e.RequestObservedAtUnixNano += 100
				}
			}
			out[recordKey{Conn: r.Conn, Seq: r.Seq}] = r
		}
		return out
	}
	for _, tc := range []struct {
		name            string
		base, candidate int
		wantMatch       bool
	}{
		{"cold", 0, 0, true},
		{"warm", 1, 1, true},
		{"unexpected warmup", 0, 1, false},
		{"lost warmup", 1, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, candidate, err := gatewayComparisonInputs(project(t, wsRefreshTestRows(tc.base), false), project(t, wsRefreshTestRows(tc.candidate), true))
			require.NoError(t, err)
			require.Len(t, base, 5+tc.base)
			require.Len(t, candidate, 5+tc.candidate)
			require.Equal(t, tc.wantMatch, compareRecords(wsRefreshRecording, base, candidate, false) == 0)
		})
	}

	for _, fault := range []string{
		"first 401", "second 401", "refresh receipt", "upgrade", "warmup body", "business body",
		"warmup terminal usage", "business delta", "business terminal usage",
	} {
		t.Run(fault, func(t *testing.T) {
			rows := wsRefreshTestRows(1)
			warm, turn := &rows[len(rows)-2], &rows[len(rows)-1]
			switch fault {
			case "first 401":
				rows[0].NativeResponse.Status = 426
			case "second 401":
				rows[1].NativeResponse.Status = 426
			case "refresh receipt":
				rows[2].NativeResponse.Status = 400
			case "upgrade":
				rows[4].NativeResponse.Status = 401
			case "warmup body":
				warm.BodyJSON = bytes.Replace(warm.BodyJSON, []byte(`"xhigh"`), []byte(`"high"`), 1)
			case "business body":
				turn.BodyJSON = bytes.Replace(turn.BodyJSON, []byte("synthetic instructions"), []byte("different instructions"), 1)
			case "business delta":
				events := turn.NativeResponse.Events
				for i := range events {
					events[i] = bytes.Replace(events[i], []byte(`"delta":"ok"`), []byte(`"delta":"changed"`), 1)
				}
			case "warmup terminal usage", "business terminal usage":
				events := turn.NativeResponse.Events
				if fault == "warmup terminal usage" {
					events = warm.NativeResponse.Events
				}
				last := len(events) - 1
				events[last] = bytes.Replace(events[last], []byte(`"total_tokens":12`), []byte(`"total_tokens":13`), 1)
			}
			base, candidate, err := gatewayComparisonInputs(project(t, wsRefreshTestRows(1), false), project(t, rows, true))
			require.NoError(t, err)
			require.Positive(t, compareRecords(wsRefreshRecording, base, candidate, false))
		})
	}
}
