//go:build unit && linux

package repository

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codexwire"
	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

func TestCodex01800BusinessResponseEncoding(t *testing.T) {
	for _, path := range []string{"models", "responses", "responses/compact", "realtime/calls"} {
		t.Run(path, func(t *testing.T) {
			method := http.MethodPost
			if path == "models" {
				method = http.MethodGet
			}
			r, err := http.NewRequestWithContext(service.WithCodexBusinessHTTP(t.Context(), true), method, "https://example.invalid/backend-api/codex/"+path, nil)
			require.NoError(t, err)
			r.Header.Set("User-Agent", "codex_exec/0.180.0")
			r.Header.Set("Range", "bytes=0-1")
			original := r.Header.Clone()
			ordered := codexwire.OrderCodexHTTPHeadersForPath(r.URL.Path, r.Header)
			require.Equal(t, ordered, codexBusinessHTTPHeaders(r), "a matching UA cannot enroll a request")

			fields := appendCodexReleaseEncoding(ordered)
			require.Len(t, fields, len(ordered)+1)
			require.Equal(t, codexwire.HeaderKV{Name: "accept-encoding", Value: "zstd,gzip"}, fields[len(ordered)])
			require.Equal(t, fields, appendCodexReleaseEncoding(fields))
			require.Equal(t, original, r.Header, "do not add HTTP defaults to the Live snapshot")
			r.Header["accept-encoding"] = []string{"identity"}
			explicit := codexwire.OrderCodexHTTPHeadersForPath(r.URL.Path, r.Header)
			require.Equal(t, explicit, appendCodexReleaseEncoding(explicit))
		})
	}
}

func TestCodex01800DeviceGoEncodingAndOwnership(t *testing.T) {
	auxiliaryTestRollout(t, `{"mode":"off"}`)
	const plain = "synthetic body"
	var gz bytes.Buffer
	g := gzip.NewWriter(&gz)
	_, err := io.WriteString(g, plain)
	require.NoError(t, err)
	require.NoError(t, g.Close())
	z, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
	require.NoError(t, err)
	compressed := z.EncodeAll([]byte(plain), nil)
	require.NoError(t, z.Close())

	seen := make(chan http.Header, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		seen <- r.Header.Clone()
		switch {
		case r.Header.Get("Accept-Encoding") == "":
			_, _ = io.WriteString(w, plain)
		case r.URL.Path == "/oauth/token":
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gz.Bytes())
		default:
			w.Header().Set("Content-Encoding", "zstd")
			_, _ = w.Write(compressed)
		}
	}))
	defer server.Close()
	const login = "grant_type=authorization_code&client_id=" + openai.ClientID
	const refresh = `{"grant_type":"refresh_token","client_id":"` + openai.ClientID + `"}`
	const quota = "/backend-api/wham/"
	bound := auxiliaryTestContext(t, 11)
	for _, tc := range []struct {
		name, method, path, body string
		ctx                      context.Context
		release                  bool
	}{
		{"login", "POST", "/oauth/token", login, t.Context(), true},
		{"alternate_login", "POST", "/oauth/token", login + "-other", t.Context(), false},
		{"refresh", "POST", "/oauth/token", refresh, bound, true},
		{"unbound_refresh", "POST", "/oauth/token", refresh, t.Context(), false},
		{"usage", "GET", quota + "usage", "", bound, true},
		{"credits", "GET", quota + "rate-limit-reset-credits", "", bound, true},
		{"other_owner", "GET", quota + "usage", "", openai.WithCodexAuthAccount(bound, 12), false},
		{"privacy", "GET", "/backend-api/accounts/check", "", bound, false},
		{"consume", "POST", quota + "rate-limit-reset-credits/consume", "{}", bound, true},
		{"unbound_consume", "POST", quota + "rate-limit-reset-credits/consume", "{}", t.Context(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(tc.ctx, 5*time.Second)
			defer cancel()
			r, err := http.NewRequestWithContext(ctx, tc.method, server.URL+tc.path, strings.NewReader(tc.body))
			require.NoError(t, err)
			r.Header.Set("Accept-Encoding", "br")
			r.Header.Set("User-Agent", "codex_exec/0.180.0")
			original := r.Header.Clone()
			rt := &codexDeviceRoundTripper{authCode: strings.HasPrefix(tc.body, "grant_type="), refresh: tc.body == refresh, timeout: 5 * time.Second}
			if strings.HasSuffix(tc.path, "/consume") {
				_, eligible := rt.rustAuxiliaryOwner(r, []byte(tc.body))
				require.False(t, eligible)
			}
			res, err := rt.RoundTrip(r)
			require.NoError(t, err)
			defer res.Body.Close()
			if rt.quotaH1 != nil {
				defer rt.quotaH1.CloseAll()
			}
			require.Equal(t, original, r.Header)
			require.Len(t, seen, 1)
			wire := <-seen
			if tc.release {
				require.Equal(t, []string{"zstd,gzip"}, wire.Values("Accept-Encoding"))
				require.Empty(t, res.Header.Get("Content-Encoding"))
				require.Empty(t, res.Header.Get("Content-Length"))
				require.Equal(t, int64(-1), res.ContentLength)
			} else {
				require.Empty(t, wire.Values("Accept-Encoding"))
			}
			got, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			require.Equal(t, plain, string(got))
		})
	}
}
