package repository

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/x509"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codexwire"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

func sourceBuildCompressionRequest(t *testing.T, method, url string) *http.Request {
	t.Helper()
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader("{}")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	r, err := http.NewRequestWithContext(ctx, method, url, body)
	require.NoError(t, err)
	r.Header.Set("User-Agent", "codex_exec/0.0.0 (Linux; x86_64) synthetic")
	r.Header.Set("Originator", "codex_exec")
	if r.URL.Path != "/oauth/token" {
		r.Header.Set("Version", "0.0.0")
	}
	return r
}

func TestCodexResponseEncodingNegotiatedAndDecoded(t *testing.T) {
	for _, tc := range []struct {
		name, method, path, coding string
		h2                         bool
	}{
		{"models H1", "GET", "/backend-api/codex/models", "zstd", false},
		{"models H2", "GET", "/backend-api/codex/models", "gzip", true},
		{"responses H1", "POST", "/backend-api/codex/responses", "gzip", false},
		{"responses H2", "POST", "/backend-api/codex/responses", "zstd", true},
		{"token H1", "POST", "/oauth/token", "gzip", false},
		{"token H2", "POST", "/oauth/token", "zstd", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const plain = "synthetic compressed response"
			var wire bytes.Buffer
			var writer io.WriteCloser
			if tc.coding == "gzip" {
				writer = gzip.NewWriter(&wire)
			} else {
				enc, err := zstd.NewWriter(&wire)
				require.NoError(t, err)
				writer = enc
			}
			_, err := io.WriteString(writer, plain)
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if (r.ProtoMajor == 2) != tc.h2 || len(r.Header.Values("Accept-Encoding")) != 1 || r.Header.Get("Accept-Encoding") != "zstd,gzip" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Encoding", tc.coding)
				_, _ = w.Write(wire.Bytes())
			}))
			server.EnableHTTP2 = tc.h2
			server.StartTLS()
			t.Cleanup(server.Close)
			profileName := "openssl36"
			if tc.h2 {
				profileName = "rustls-h2"
			}
			profile := *tlsfingerprint.BuiltinProfile(profileName)
			profile.RootCAs = x509.NewCertPool()
			profile.RootCAs.AddCert(server.Certificate())
			r := sourceBuildCompressionRequest(t, tc.method, server.URL+tc.path)
			upstream := &httpUpstreamService{}
			var response *http.Response
			switch {
			case tc.path == "/oauth/token":
				tr := &codexDeviceRoundTripper{profile: &profile, timeout: 5 * time.Second, authH2: tc.h2}
				key := codexAuthPoolKey(r.Context(), r.URL.String(), r.Header, []byte("{}"))
				t.Cleanup(func() { codexAuthH2Pool.Retire(key) })
				response, err = tr.RoundTrip(r)
			case tc.h2:
				t.Cleanup(func() { upstream.codexH2().CloseAll() })
				response, err = upstream.doCodexH2Uncontrolled(r, "", 21, &profile)
			default:
				response, err = upstream.doCodexH1Uncontrolled(r, "", &profile, service.HTTPUpstreamProfileOpenAI)
			}
			require.NoError(t, err)
			defer response.Body.Close()
			require.Equal(t, http.StatusOK, response.StatusCode)
			require.Empty(t, response.Header.Get("Content-Encoding"))
			require.Empty(t, response.Header.Get("Content-Length"))
			require.Equal(t, int64(-1), response.ContentLength)
			data, err := io.ReadAll(response.Body)
			require.NoError(t, err)
			require.Equal(t, plain, string(data))
			require.Empty(t, r.Header.Get("Accept-Encoding"))
		})
	}
}

func TestCodexResponseEncodingPreservesExplicitChoicesAndLegacyClients(t *testing.T) {
	for _, tc := range []struct{ name, path, key, value string }{
		{"release", "/backend-api/codex/models", "User-Agent", "codex_exec/0.164.0 (Linux; x86_64) synthetic"},
		{"mismatched identity", "/backend-api/codex/models", "Originator", "other"},
		{"mismatched version", "/backend-api/codex/models", "Version", "0.164.0"},
		{"range", "/backend-api/codex/models", "Range", "bytes=0-1"},
		{"explicit", "/backend-api/codex/models", "Accept-Encoding", "identity"},
		{"other route", "/backend-api/wham/usage", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := sourceBuildCompressionRequest(t, "GET", "https://example.invalid"+tc.path)
			if tc.key != "" {
				r.Header.Set(tc.key, tc.value)
			}
			ordered := codexwire.OrderCodexHTTPHeadersForPath(r.URL.Path, r.Header)
			require.Equal(t, ordered, appendCodexResponseEncoding(r, ordered))
		})
	}
}
