package reauthruntime

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func archive(t *testing.T, entries []*tar.Header, content []string) []byte {
	t.Helper()
	var data bytes.Buffer
	gz := gzip.NewWriter(&data)
	tw := tar.NewWriter(gz)
	for i, h := range entries {
		require.NoError(t, tw.WriteHeader(h))
		if h.Typeflag == tar.TypeReg {
			_, err := tw.Write([]byte(content[i]))
			require.NoError(t, err)
		}
	}
	require.NoError(t, tw.Close())
	require.NoError(t, gz.Close())
	return data.Bytes()
}

func TestExtractRejectsEscapesAndLinks(t *testing.T) {
	for _, h := range []*tar.Header{
		{Name: "../escape", Typeflag: tar.TypeReg, Size: 1},
		{Name: "/escape", Typeflag: tar.TypeReg, Size: 1},
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../escape"},
		{Name: "device", Typeflag: tar.TypeChar},
	} {
		t.Run(h.Name, func(t *testing.T) {
			require.Error(t, extract(archive(t, []*tar.Header{h}, []string{"x"}), t.TempDir()))
		})
	}
}

func TestExtractPreservesExecutableAndRejectsDuplicate(t *testing.T) {
	root := t.TempDir()
	h := &tar.Header{Name: "bin/run", Typeflag: tar.TypeReg, Size: 4, Mode: 0755}
	require.NoError(t, extract(archive(t, []*tar.Header{h}, []string{"test"}), root))
	info, err := os.Stat(filepath.Join(root, "bin/run"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0700), info.Mode().Perm())
	require.Error(t, extract(archive(t, []*tar.Header{h}, []string{"test"}), root))
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestResolveRuntimeRelease(t *testing.T) {
	const forkPage = "https://github.com/zuchengchen/sub2api/releases/tag/czc-v2026.12.19.3"
	tests := []struct {
		name, version, releaseURL, repository, tag string
	}{
		{name: "Ranxi default", version: "2.30.2", repository: "ranxi2001/sub2api", tag: "v2.30.2"},
		{name: "Ranxi explicit", version: "2.30.2", releaseURL: "https://github.com/ranxi2001/sub2api/releases/tag/v2.30.2", repository: "ranxi2001/sub2api", tag: "v2.30.2"},
		{name: "Ranxi prerelease", version: "2.30.2-rc.1", repository: "ranxi2001/sub2api", tag: "v2.30.2-rc.1"},
		{name: "customized", version: "0.2.29.8", releaseURL: forkPage, repository: "zuchengchen/sub2api", tag: "czc-v2026.12.19.3"},
		{name: "untagged customized", version: "0.2.29.8"},
		{name: "incorrect customized version", version: "0.2.29", releaseURL: forkPage},
		{name: "other owner", version: "0.2.29.8", releaseURL: strings.Replace(forkPage, "zuchengchen", "other", 1)},
		{name: "other host", version: "0.2.29.8", releaseURL: strings.Replace(forkPage, "github.com", "github.com.invalid", 1)},
		{name: "userinfo", version: "0.2.29.8", releaseURL: strings.Replace(forkPage, "github.com", "tester@github.com", 1)},
		{name: "query", version: "0.2.29.8", releaseURL: forkPage + "?asset=worker"},
		{name: "fragment", version: "0.2.29.8", releaseURL: forkPage + "#worker"},
		{name: "extra path", version: "0.2.29.8", releaseURL: forkPage + "/extra"},
		{name: "encoded path", version: "0.2.29.8", releaseURL: forkPage + "%2fextra"},
		{name: "Ranxi mismatch", version: "2.30.2", releaseURL: "https://github.com/ranxi2001/sub2api/releases/tag/v2.30.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := New(t.TempDir(), tt.version, "", "", tt.releaseURL)
			defer m.Stop()
			require.Equal(t, tt.repository, m.releaseRepository)
			require.Equal(t, tt.tag, m.releaseTag)
			if tt.tag == "" {
				_, err := m.prepare(context.Background())
				require.ErrorContains(t, err, "verified release required")
			}
		})
	}
}

func TestPrepareUsesExactCustomizedReleaseAndRunsSelfCheck(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux runtime")
	}
	root := t.TempDir()
	const version = "0.2.29.8"
	const selfCheck = "#!/bin/sh\n[ \"$1\" = \"${0%/*}/worker.py\" ] && [ \"$2\" = --check ]\n"
	data := archive(t, []*tar.Header{{Name: "python", Typeflag: tar.TypeReg, Size: int64(len(selfCheck)), Mode: 0755}}, []string{selfCheck})
	digest := sha256.Sum256(data)
	name := "sub2api-reauth_" + version + "_linux_" + runtime.GOARCH + ".tar.gz"
	manifest, err := json.Marshal(map[string]any{"assets": []map[string]string{{"name": name, "digest": "sha256:" + hex.EncodeToString(digest[:])}}})
	require.NoError(t, err)
	first := ""
	for _, tag := range []string{"czc-v2026.12.19.3", "czc-v2026.12.19.4"} {
		page := "https://github.com/zuchengchen/sub2api/releases/tag/" + tag
		manifestURL := "https://api.github.com/repos/zuchengchen/sub2api/releases/tags/" + tag
		archiveURL := "https://github.com/zuchengchen/sub2api/releases/download/" + tag + "/" + name
		var requested []string
		m := New(root, version, "http://127.0.0.1:4040", strings.Repeat("x", 64), page)
		defer m.Stop()
		m.client = &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
			got := req.URL.String()
			requested = append(requested, got)
			body := data
			if got == manifestURL {
				body = manifest
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{}}, nil
		})}
		dir, err := m.prepare(context.Background())
		require.NoError(t, err)
		require.Equal(t, []string{manifestURL, archiveURL}, requested)
		verified, err := os.ReadFile(filepath.Join(dir, "ready"))
		require.NoError(t, err)
		require.Equal(t, hex.EncodeToString(digest[:]), string(verified))
		if first == "" {
			first = dir
		} else {
			require.NotEqual(t, first, dir)
		}
	}
}

func TestPrepareVerifiesDigestBeforeExecutingAndReusesCache(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux runtime")
	}
	for _, valid := range []bool{false, true} {
		t.Run(map[bool]string{true: "valid", false: "tampered"}[valid], func(t *testing.T) {
			root := t.TempDir()
			script := "#!/bin/sh\nexit 0\n"
			data := archive(t, []*tar.Header{{Name: "python", Typeflag: tar.TypeReg, Size: int64(len(script)), Mode: 0755}}, []string{script})
			sum := sha256.Sum256(data)
			digest := hex.EncodeToString(sum[:])
			if !valid {
				digest = strings.Repeat("0", 64)
			}
			requests := 0
			m := New(root, "1.2.3", "http://127.0.0.1:4040", strings.Repeat("x", 64), "")
			m.client = &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				require.NotContains(t, req.URL.String(), m.token)
				body := data
				if strings.Contains(req.URL.Path, "/releases/tags/") {
					body, _ = json.Marshal(map[string]any{"assets": []map[string]string{{"name": "sub2api-reauth_1.2.3_linux_" + runtime.GOARCH + ".tar.gz", "digest": "sha256:" + digest}}})
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(body)), Header: http.Header{}}, nil
			})}
			dir, err := m.prepare(context.Background())
			if !valid {
				require.ErrorContains(t, err, "checksum")
				return
			}
			require.NoError(t, err)
			require.FileExists(t, filepath.Join(dir, "ready"))
			_, err = m.prepare(context.Background())
			require.NoError(t, err)
			require.Equal(t, 2, requests)
		})
	}
}

func TestStopCancelsPreparationAndCannotRestart(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux runtime preparation")
	}
	m := New(t.TempDir(), "1.2.3", "http://127.0.0.1:4040", strings.Repeat("x", 64), "")
	entered := make(chan struct{})
	m.client = &http.Client{Transport: transportFunc(func(req *http.Request) (*http.Response, error) {
		close(entered)
		<-req.Context().Done()
		return nil, req.Context().Err()
	})}
	m.Ensure()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("preparation did not start")
	}
	m.Stop()
	require.Equal(t, "unavailable", m.Status().State)
	m.Ensure()
	require.False(t, m.started)
}

func TestManagedProcessGetsOnlyWorkerEnvironmentAndStops(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux process supervision")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "1.2.3-linux-"+runtime.GOARCH)
	require.NoError(t, os.MkdirAll(dir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ready"), []byte("cached"), 0600))
	script := "#!/bin/sh\nprintf '%s' \"$OPENAI_REAUTH_WORKER_TOKEN\" > worker-token\nprintf '%s' \"$DATABASE_PASSWORD\" > unrelated-secret\nprintf '%s' \"$OPENAI_REAUTH_CONCURRENCY\" > concurrency\nexec /bin/sleep 60\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "python"), []byte(script), 0700))
	t.Setenv("OPENAI_REAUTH_CONCURRENCY", "4")
	t.Setenv("DATABASE_PASSWORD", "must-not-inherit")
	m := New(root, "1.2.3", "http://127.0.0.1:4040", "synthetic-worker-token", "")
	m.Ensure()
	defer m.Stop()
	// Child output can precede the parent's running status update after Start.
	// Wait for both independently, including the last environment file write.
	require.Eventually(t, func() bool {
		return m.Status().State == "running"
	}, 5*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		got, err := os.ReadFile(filepath.Join(dir, "concurrency"))
		return err == nil && string(got) == "4"
	}, 5*time.Second, 10*time.Millisecond)
	got, err := os.ReadFile(filepath.Join(dir, "worker-token"))
	require.NoError(t, err)
	require.Equal(t, "synthetic-worker-token", string(got))
	got, err = os.ReadFile(filepath.Join(dir, "unrelated-secret"))
	require.NoError(t, err)
	require.Empty(t, got)
	got, err = os.ReadFile(filepath.Join(dir, "concurrency"))
	require.NoError(t, err)
	require.Equal(t, "4", string(got))
	m.Stop()
	require.Equal(t, "stopped", m.Status().State)
}
