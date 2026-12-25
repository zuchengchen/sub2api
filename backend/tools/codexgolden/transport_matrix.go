//go:build linux

package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	matrixCLI          = "codex-cli 0.180.0"
	matrixTransportEnv = "CODEX_TRAFFIC_TRANSPORT"
	matrixCommit       = "cc8ab2ea5654c15673ca3095fee461c88429a0c3"
	matrixModels       = "46a084eb29fd60c0c70794695f30cf0a427f02622e5c5888001bd010de64d8cb"
)

// Release rust-v0.180.0 codex-package-x86_64-unknown-linux-musl.tar.zst
// SHA-256 dcc97abc0a36f577c9705f9906e3fdfb041561389dacf1e1ed18e3f09f0128a1.
// The npm wrapper can have the same CLI bytes but omit the exec server.
var matrixPackage = map[string]string{
	"bin/codex":                "046cfe6da4cb02263537141873d63f8a7b457062aabc4a47d99a08c37ccec51b",
	"bin/codex-code-mode-host": "9bfdaf2e6b076332cef23bc463e7546688400a5cb2ea9ccce45d31c0be907012",
	"bin/codex-exec-server":    "75b4aa670ea729f73730eb7f81950d937322c9b8a97b234e0b22326410aa23d6",
	"codex-package.json":       "2be8dada0cb7fca98c0ff5db2c1d017c2c8623772a0b0b4d4a5f09ab2ed42a41",
	"codex-path/rg":            "a60f4ad2206cb0234c077d9789231fd8a0f9895ff2e2dbbb3d2c944dc14b2613",
	"codex-resources/bwrap":    "91a245ea678a7ae642f383a22576c3c476d0d6d3e2321a553f3ed8d4d487ed74",
}

func checkMatrixIsolation() error {
	links, err := net.Interfaces()
	if err != nil {
		return err
	}
	if len(links) != 1 || links[0].Name != "lo" || links[0].Flags&net.FlagLoopback == 0 || links[0].Flags&net.FlagUp == 0 {
		return errors.New("recording requires an isolated lo-only namespace")
	}
	return nil
}

func bindMatrixPackage(meta map[string]any, bin string) error {
	if meta["codex_version"] != matrixCLI {
		return nil
	}
	if err := checkMatrixIsolation(); err != nil {
		return err
	}
	if meta["source_commit"] != matrixCommit || meta["binary_sha256"] != matrixPackage["bin/codex"] || meta["models_sha256"] != matrixModels || meta["source_build_receipt_sha256"] != nil {
		return errors.New("expected fixed 0.180.0 Linux release and model catalog")
	}
	if err := validateMatrixPackage(bin); err != nil {
		return err
	}
	meta["package_files_sha256"] = fixtureSHA(mustJSON(matrixPackage))
	return nil
}

func validateMatrixPackage(bin string) error {
	base := filepath.Dir(filepath.Dir(bin))
	if !filepath.IsAbs(bin) || filepath.Join(base, "bin", "codex") != bin {
		return errors.New("supply the absolute packaged bin/codex path")
	}
	for name, digest := range matrixPackage {
		file := filepath.Join(base, name)
		if path, err := filepath.EvalSymlinks(file); err != nil || path != file {
			return fmt.Errorf("missing or redirected release file %s", name)
		}
		st, err := os.Lstat(file)
		if err != nil || !st.Mode().IsRegular() || (name != "codex-package.json" && st.Mode()&0111 == 0) {
			return fmt.Errorf("invalid release file %s", name)
		}
		actual, err := fixtureFileSHA(file)
		if err != nil || actual != digest {
			return fmt.Errorf("release digest mismatch for %s", name)
		}
	}
	return nil
}

// Only the current release requires an explicit route. Never run a historical
// fixture as a substitute for a requested entry in the new matrix.
func selectGatewayTransport(version, requested string) (string, error) {
	if version == matrixCLI {
		if requested != "go" && requested != "rust" {
			return "", fmt.Errorf("%s must be go or rust for %s", matrixTransportEnv, matrixCLI)
		}
		return requested, nil
	}
	if requested != "" {
		return "", errors.New("explicit transport requires the pinned CLI release")
	}
	if version == rustReleaseCLI {
		return "rust", nil
	}
	return "go", nil
}

func (meta captureMetadata) validateMatrix() error {
	if meta.Version != matrixCLI {
		if meta.GatewayTransport != "" || meta.PackageFilesHash != "" || meta.GatewayBinaryHash != "" || meta.GoEvidenceHashes != nil {
			return errors.New("unexpected matrix fields in historical capture")
		}
		return nil
	}
	if meta.Commit != matrixCommit || meta.BinaryHash != matrixPackage["bin/codex"] || meta.ModelsHash != matrixModels || meta.SourceBuildReceiptHash != "" || meta.PackageFilesHash != fixtureSHA(mustJSON(matrixPackage)) {
		return errors.New("unexpected 0.180.0 release inputs")
	}
	if meta.Recorder != "backend/tools/codexgolden gateway" {
		if meta.GatewayTransport != "" || meta.GatewayBinaryHash != "" || meta.GoEvidenceHashes != nil || meta.GatewayConfigHash != "" || meta.GatewayMode != "" {
			return errors.New("candidate fields in direct capture")
		}
		return nil
	}
	if _, err := selectGatewayTransport(meta.Version, meta.GatewayTransport); err != nil {
		return err
	}
	digest := regexp.MustCompile("^[0-9a-f]{64}$")
	if !digest.MatchString(meta.GatewayBinaryHash) {
		return errors.New("missing gateway recorder digest")
	}
	if meta.GatewayTransport == "go" {
		if len(meta.GoEvidenceHashes) != len(fullScenarioNames)+1 || meta.RustBinaryHash != "" || meta.RustBuild != "" || meta.RustEvidenceHashes != nil {
			return errors.New("expected only Go evidence")
		}
		for _, key := range append([]string{"native"}, fullScenarioNames...) {
			if !digest.MatchString(meta.GoEvidenceHashes[key]) {
				return fmt.Errorf("invalid Go proof digest %s", key)
			}
		}
	} else if meta.GoEvidenceHashes != nil {
		return errors.New("Go evidence in Rust capture")
	}
	return nil
}

func (meta captureMetadata) requiresReleaseChecks() bool {
	return meta.SourceBuildReceiptHash != "" || meta.Version == rustReleaseCLI || meta.Version == matrixCLI
}

func (meta captureMetadata) checkComparisonTarget() error {
	if requested := os.Getenv(matrixTransportEnv); requested != "" && (meta.Version != matrixCLI || meta.GatewayTransport != requested) {
		return errors.New("wrong candidate for requested transport")
	}
	if meta.Version == matrixCLI {
		if meta.Recorder != "backend/tools/codexgolden gateway" {
			return errors.New("matrix comparison requires a gateway candidate")
		}
		if mode := os.Getenv("CODEX_TRAFFIC_INGRESS_MODE"); mode != "" && mode != meta.GatewayMode {
			return errors.New("wrong candidate for requested ingress mode")
		}
		fmt.Printf("checking %s via %s / %s (%s)\n", strings.TrimPrefix(meta.Version, "codex-cli "), meta.GatewayTransport, meta.GatewayMode, meta.TLSMode)
	}
	return nil
}
