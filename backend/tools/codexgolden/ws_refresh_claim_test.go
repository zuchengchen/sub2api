//go:build linux

package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

const claimTestLine = `2026-12-13T23:18:00.123456Z DEBUG startup_prewarm.resolve: codex_core::session::startup_prewarm: regular turn claimed the startup prewarm state="before_warmup"`

func TestWSRefreshClaimOnlyForSourceWS401(t *testing.T) {
	t.Setenv("CODEXGOLDEN_SOURCE_BUILD_RECEIPT", "")
	require.Nil(t, newWSRefreshClaim(wsRefreshTestScenario()))
	natural := recordingConfigHash()
	t.Setenv("CODEXGOLDEN_SOURCE_BUILD_RECEIPT", "fixture")
	require.NotEqual(t, natural, recordingConfigHash())
	require.NotNil(t, newWSRefreshClaim(wsRefreshTestScenario()))
	for _, name := range []string{"ws_initial", "ws_tool_loop", "http_fallback_tool_loop", "http_unauthorized_refresh", "ws_compaction", "tls"} {
		sc := wsRefreshTestScenario()
		sc.Name = name
		require.Nil(t, newWSRefreshClaim(sc))
	}
	sc := wsRefreshTestScenario()
	sc.RejectWebSocket = true
	require.Nil(t, newWSRefreshClaim(sc))
}

func TestWSRefreshClaimSplitLineBeforeUpgrade(t *testing.T) {
	t.Setenv("CODEXGOLDEN_SOURCE_BUILD_RECEIPT", "fixture")
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		g := newWSRefreshClaim(wsRefreshTestScenario())
		res := make(chan error, 1)
		go func() { res <- g.beforeUpgrade(17, 23, 5*time.Second) }()
		for _, c := range []byte("unrelated startup line\n" + claimTestLine) {
			n, err := g.Write([]byte{c})
			require.NoError(t, err)
			require.Equal(t, 1, n)
		}
		synctest.Wait()
		require.Empty(t, res, "partial line must not authorize the upgrade")
		_, err := g.Write([]byte("\nother line\n"))
		require.NoError(t, err)
		require.NoError(t, <-res)
		require.NoError(t, g.save(dir))
		raw, err := os.ReadFile(filepath.Join(dir, "ws-refresh-claim.json"))
		require.NoError(t, err)
		var p wsClaimEvidence
		require.NoError(t, json.Unmarshal(raw, &p))
		require.Equal(t, 17, p.RequestSeq)
		require.Equal(t, 23, p.Conn)
		require.Equal(t, "before_warmup", p.State)
		require.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(claimTestLine))), p.LineSHA256)
		require.Positive(t, p.Observed)
		require.GreaterOrEqual(t, p.Released, p.Observed)
	})
}

func TestWSRefreshClaimRejectsInvalidSignals(t *testing.T) {
	t.Setenv("CODEXGOLDEN_SOURCE_BUILD_RECEIPT", "fixture")
	line := claimTestLine + "\n"
	for name, log := range map[string]string{
		"wrong span":     strings.Replace(line, "startup_prewarm.resolve", "other", 1),
		"embedded event": strings.Replace(line, "DEBUG ", "DEBUG unrelated: ", 1),
		"setup failed":   line + " WARN codex_core::session::startup_prewarm: startup websocket prewarm setup failed: fixture\n",
		"timed out":      line + " INFO codex_core::session::startup_prewarm: startup websocket prewarm timed out before the first turn could use it\n",
		"missing":        "unrelated startup line\n",
		"truncated":      claimTestLine,
		"wrong state":    strings.Replace(line, "before_warmup", "in_flight", 1),
		"finished":       strings.Replace(line, "before_warmup", "finished", 1),
		"wrong target":   strings.Replace(line, "codex_core", "other", 1),
		"wrong level":    strings.Replace(line, "DEBUG", "INFO", 1),
		"ambiguous":      strings.Replace(line, "\n", ` state="finished"`+"\n", 1),
		"duplicate":      line + line,
		"oversized":      strings.Repeat("x", 1<<20+1) + "\n" + line,
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			synctest.Test(t, func(t *testing.T) {
				g := newWSRefreshClaim(wsRefreshTestScenario())
				_, err := g.Write([]byte(log))
				require.NoError(t, err)
				require.Error(t, g.beforeUpgrade(2, 5, 5*time.Second))
				_, err = g.Write([]byte(line))
				require.NoError(t, err)
				require.Error(t, g.beforeUpgrade(3, 6, 5*time.Second), "a late signal cannot rescue a failed recording")
				require.Error(t, g.save(dir))
				require.NoFileExists(t, filepath.Join(dir, "ws-refresh-claim.json"))
			})
		})
	}
}

func TestWSRefreshClaimNoReuse(t *testing.T) {
	t.Setenv("CODEXGOLDEN_SOURCE_BUILD_RECEIPT", "fixture")
	for _, trial := range []string{"duplicate after upgrade", "second upgrade", "no upgrade", "late truncation"} {
		t.Run(trial, func(t *testing.T) {
			g := newWSRefreshClaim(wsRefreshTestScenario())
			_, err := g.Write([]byte(claimTestLine + "\n"))
			require.NoError(t, err)
			if trial != "no upgrade" {
				require.NoError(t, g.beforeUpgrade(2, 3, time.Second))
			}
			switch trial {
			case "duplicate after upgrade":
				_, err = g.Write([]byte(claimTestLine + "\n"))
				require.NoError(t, err)
			case "second upgrade":
				require.Error(t, g.beforeUpgrade(3, 4, time.Second))
			case "late truncation":
				_, err = g.Write([]byte(claimTestLine))
				require.NoError(t, err)
			}
			require.Error(t, g.save(t.TempDir()))
		})
	}
}
