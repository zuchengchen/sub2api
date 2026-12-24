//go:build linux

package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/codextransport"
)

const rustReleaseCLI = "codex-cli 0.177.3"
const rustSocketEnv = "SUB2API_CODEX_RUST_SOCKET"
const rustTestBinEnv = "SUB2API_CODEX_RUST_TEST_BIN"

func fixtureSHA(body []byte) string { return fmt.Sprintf("%x", sha256.Sum256(body)) }

func fixtureFileSHA(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// The test proxy must see the real authority so that CONNECT, SNI, TLS
// verification, and OAuth rules are exercised unchanged. Its only destination
// is the synthetic upstream. Refuse any host with a non-loopback interface.
func rustTestArtifact() (string, string, error) {
	links, err := net.Interfaces()
	if err != nil {
		return "", "", err
	}
	if len(links) != 1 || links[0].Name != "lo" || links[0].Flags&net.FlagLoopback == 0 || links[0].Flags&net.FlagUp == 0 {
		return "", "", errors.New("Rust acceptance requires an isolated lo-only namespace")
	}
	bin := os.Getenv(rustTestBinEnv)
	if !filepath.IsAbs(bin) || filepath.Clean(bin) != bin {
		return "", "", errors.New("missing absolute release worker path")
	}
	st, err := os.Lstat(bin)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0111 == 0 || st.Mode().Perm()&0022 != 0 {
		return "", "", errors.New("invalid release worker executable")
	}
	sum, err := fixtureFileSHA(bin)
	if err != nil {
		return "", "", err
	}
	if expected := os.Getenv("SUB2API_CODEX_RUST_TEST_SHA256"); expected != "" && expected != sum {
		return "", "", errors.New("unexpected Rust release digest")
	}
	return bin, sum, nil
}

type rustProcess struct {
	cmd             *exec.Cmd
	done            chan error
	directory, path string
	witness         *rustTunnelWitness
	relay           *rustIPCRelay
	before          codextransport.Status
	started         int64
}

func (p *rustProcess) snapshot() (codextransport.Status, error) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		status := codextransport.Snapshot(context.Background())
		if status.Mode == "all" && status.Healthy && status.Protocol == codextransport.Version && status.Version == codextransport.Version && status.Build != "" && !status.Degraded && status.InFlight == 0 &&
			status.ActiveHTTP != nil && *status.ActiveHTTP == 0 && status.ActiveWS != nil && *status.ActiveWS == 0 && status.Queued != nil && *status.Queued == 0 && p.witness.peer.alive() {
			return status, nil
		}
		if time.Now().After(deadline) {
			return status, errors.New("worker failed idle/version/health check")
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func launchRustProcess(bin, expected, ca string) (*rustProcess, error) {
	dir, err := os.MkdirTemp("", "cg-")
	if err != nil {
		return nil, err
	}
	p := &rustProcess{directory: dir, path: filepath.Join(dir, "w"), started: time.Now().UTC().UnixNano()}
	ready := false
	defer func() {
		if !ready {
			_ = p.stop()
		}
	}()
	if !filepath.IsAbs(p.path) || len(p.path) > 105 {
		return nil, errors.New("invalid fixture socket path")
	}
	rollout := filepath.Join(dir, "rollout.json")
	if err = os.WriteFile(rollout, []byte(`{"mode":"all"}`), 0600); err != nil {
		return nil, err
	}
	if err = os.Setenv(codextransport.RolloutEnv, rollout); err != nil {
		return nil, err
	}
	if err = os.Setenv(rustSocketEnv, p.path); err != nil {
		return nil, err
	}
	cmd := exec.Command(bin)
	cmd.Dir = dir
	cmd.Env = []string{rustSocketEnv + "=" + p.path}
	if ca != "" {
		abs, e := filepath.Abs(ca)
		if e != nil {
			return nil, e
		}
		cmd.Env = append(cmd.Env, "CODEX_CA_CERTIFICATE="+abs)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	p.cmd, p.done = cmd, make(chan error, 1)
	go func() { p.done <- cmd.Wait() }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if st, e := os.Lstat(p.path); e == nil && st.Mode()&os.ModeSocket != 0 && st.Mode().Perm() == 0600 {
			break
		}
		if time.Now().After(deadline) {
			return nil, errors.New("private worker socket not ready")
		}
		time.Sleep(10 * time.Millisecond)
	}
	socket, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: p.path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	defer socket.Close()
	peer, err := attestRustPeer(cmd.Process.Pid, expected, socket)
	if err != nil {
		return nil, err
	}
	p.witness = &rustTunnelWitness{peer: peer}
	if err = socket.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return nil, err
	}
	if err = rustCheckHealth(socket); err != nil {
		return nil, err
	}
	_ = socket.Close()
	p.before, err = p.snapshot()
	if err != nil {
		return nil, err
	}
	ready = true
	return p, nil
}

func (p *rustProcess) observe(proxy string) error {
	path := filepath.Join(p.directory, "i")
	relay, err := newRustIPCRelay(path, p.path, proxy, p.witness.peer)
	if err != nil {
		return err
	}
	p.relay = relay
	return os.Setenv(rustSocketEnv, path)
}

func (p *rustProcess) stop() error {
	if p.directory == "" {
		return nil
	}
	defer func() { _ = os.RemoveAll(p.directory); p.directory = "" }()
	var err error
	if p.relay != nil {
		_, err = p.relay.close()
		p.relay = nil
	}
	if p.cmd != nil {
		signalErr := p.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case exit := <-p.done:
			err = errors.Join(err, signalErr, exit)
		case <-time.After(35 * time.Second):
			_ = p.cmd.Process.Kill()
			<-p.done
			err = errors.Join(err, errors.New("worker did not drain"))
		}
	}
	return errors.Join(err, os.Unsetenv(rustSocketEnv), os.Unsetenv(codextransport.RolloutEnv))
}

// Only the native probe intentionally aborts TLS after ClientHello. It must
// still prove separate HTTP and WS attempts using the real worker sockets.
func captureRustProbe(bin, expected, out, mode string) ([]map[string]any, rustProof, error) {
	p, err := launchRustProcess(bin, expected, "")
	if err != nil {
		return nil, rustProof{}, err
	}
	defer p.stop()
	hellos, err := recordGatewayNativeTLS(p.witness)
	if err != nil {
		return nil, rustProof{}, err
	}
	sockets, err := p.witness.finish(map[int]bool{1: true, 2: true})
	if err != nil {
		return nil, rustProof{}, err
	}
	after, err := p.snapshot()
	if err != nil {
		return nil, rustProof{}, err
	}
	if err = p.stop(); err != nil {
		return nil, rustProof{}, err
	}
	proof := newRustProof(p, "native", mode, after, sockets, nil)
	if err = proof.validateNative(); err != nil {
		return nil, rustProof{}, err
	}
	if err = saveRustProof(out, proof); err != nil {
		return nil, rustProof{}, err
	}
	return hellos, proof, nil
}

func (p *rustProcess) drainIPC() ([]rustIPCExchange, error) {
	if p.relay == nil {
		return nil, errors.New("missing private IPC observer")
	}
	exchanges, err := p.relay.close()
	p.relay = nil
	return exchanges, err
}

func (p *rustProcess) complete(out, name, mode string, rows []record, exchanges []rustIPCExchange) error {
	if p.relay != nil || len(exchanges) == 0 {
		return errors.New("missing drained IPC evidence")
	}
	if err := os.Setenv(rustSocketEnv, p.path); err != nil {
		return err
	}
	ids := map[int]bool{}
	for _, r := range rows {
		if r.Hop == "gateway_upstream" {
			ids[r.Conn] = true
		}
	}
	sockets, err := p.witness.finish(ids)
	if err != nil {
		return err
	}
	after, err := p.snapshot()
	if err != nil {
		return err
	}
	if err = p.stop(); err != nil {
		return err
	}
	proof := newRustProof(p, name, mode, after, sockets, exchanges)
	if err = proof.validateScenario(rows, fixtureSHA(modelsJSON)); err != nil {
		return err
	}
	return saveRustProof(out, proof)
}
