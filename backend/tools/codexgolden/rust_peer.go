//go:build linux

package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// Fixture-only provenance. Prove which process connected to the loopback
// CONNECT proxy before that proxy releases any successfully tunneled bytes.
// The gateway and the private worker run under the same UID, so validating
// UID alone or accepting a rustls-looking ClientHello would be insufficient.
type rustPeer struct {
	pid       int
	root      string
	proc, exe os.FileInfo
	digest    string
}

func attestRustPeer(workerPID int, wantDigest string, socket *net.UnixConn) (*rustPeer, error) {
	if workerPID <= 0 || workerPID == os.Getpid() || socket == nil {
		return nil, errors.New("missing distinct worker")
	}
	if err := rustSocketOwner(socket, workerPID); err != nil {
		return nil, err
	}
	return attestProcess(workerPID, wantDigest)
}

// The Linux Go gateway runs inside the recorder. Verify its own process
// identity with the same executable and descriptor checks as a Rust peer.
func attestProcess(workerPID int, wantDigest string) (*rustPeer, error) {
	root := "/proc/" + strconv.Itoa(workerPID)
	proc, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(root, "exe"))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	if _, err = io.Copy(h, f); err != nil {
		return nil, err
	}
	digest := fmt.Sprintf("%x", h.Sum(nil))
	if (workerPID != os.Getpid() || wantDigest != "") && digest != wantDigest {
		return nil, errors.New("worker executable digest mismatch")
	}
	return &rustPeer{pid: workerPID, root: root, proc: proc, exe: info, digest: digest}, nil
}

func (p *rustPeer) alive() bool {
	proc, e := os.Stat(p.root)
	exe, e2 := os.Stat(filepath.Join(p.root, "exe"))
	return e == nil && e2 == nil && os.SameFile(proc, p.proc) && os.SameFile(exe, p.exe)
}

// The fixture pins the proxy to IPv4 127.0.0.1 on Linux x86_64. Reject
// unexpected formats instead of guessing the endpoint or address family.
func procLoopback(addr net.Addr) (string, error) {
	a, ok := addr.(*net.TCPAddr)
	if !ok || a == nil || !a.IP.Equal(net.IPv4(127, 0, 0, 1)) || a.Zone != "" || a.Port <= 0 || a.Port > 65535 {
		return "", errors.New("expected fixture IPv4 loopback")
	}
	return fmt.Sprintf("0100007F:%04X", a.Port), nil
}

// /proc/<pid>/net/tcp contains every socket in that net namespace. A match
// here needs an independent check against the exact process descriptor table.
func connectedInode(raw []byte, client, server string, uid int) (string, error) {
	invalid := errors.New("incomplete or ambiguous active worker socket")
	if !bytes.HasSuffix(raw, []byte("\n")) {
		return "", invalid
	}
	rows := bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n"))
	header := strings.Fields(string(rows[0]))
	if len(header) < 4 || strings.Join(header[:4], " ") != "sl local_address rem_address st" {
		return "", invalid
	}
	var inode string
	for _, line := range rows[1:] {
		fields := strings.Fields(string(line))
		if len(fields) < 10 || !strings.HasSuffix(fields[0], ":") {
			return "", invalid
		}
		if fields[1] != client || fields[2] != server {
			continue
		}
		if inode != "" || fields[3] != "01" || fields[7] != strconv.Itoa(uid) {
			return "", invalid
		}
		i, err := strconv.ParseUint(fields[9], 10, 64)
		if err != nil || i == 0 || strconv.FormatUint(i, 10) != fields[9] {
			return "", invalid
		}
		inode = fields[9]
	}
	if inode == "" {
		return "", invalid
	}
	return inode, nil
}

func (p *rustPeer) owns(conn net.Conn) (string, error) {
	if conn == nil || !p.alive() {
		return "", errors.New("worker is not live")
	}
	client, err := procLoopback(conn.RemoteAddr())
	if err != nil {
		return "", err
	}
	proxy, err := procLoopback(conn.LocalAddr())
	if err != nil {
		return "", err
	}
	table, err := os.ReadFile(filepath.Join(p.root, "net", "tcp"))
	if err != nil {
		return "", err
	}
	inode, err := connectedInode(table, client, proxy, os.Geteuid())
	if err != nil {
		return "", err
	}
	dir := filepath.Join(p.root, "fd")
	fds, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, fd := range fds {
		t, err := os.Readlink(filepath.Join(dir, fd.Name()))
		if err == nil && t == "socket:["+inode+"]" && p.alive() {
			return inode, nil
		}
	}
	return "", errors.New("worker does not own this proxy socket")
}

type rustSocketEvidence struct {
	WorkerPID      int    `json:"worker_pid"`
	Executable     string `json:"worker_sha256"`
	Socket         string `json:"worker_socket_inode"`
	ProxySource    string `json:"worker_source"`
	Proxy          string `json:"proxy"`
	UpstreamSource string `json:"recorder_peer"`
	Upstream       string `json:"recorder"`
	Authority      string `json:"target"`
	Connection     int    `json:"connection"`
}

// One witness per scenario. Map the exact proxy tunnel to a separately
// accepted recorder connection. Never add tracking headers to product traffic.
type rustTunnelWitness struct {
	peer    *rustPeer
	mu      sync.Mutex
	tunnels []rustSocketEvidence
	failed  bool
}

func (w *rustTunnelWitness) connect(target string, client, recorder net.Conn) (err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	defer func() {
		if err != nil {
			w.failed = true
		}
	}()
	if w.peer == nil || recorder == nil || (target != "auth.openai.com:443" && target != "chatgpt.com:443") {
		return errors.New("invalid worker tunnel")
	}
	socket, err := w.peer.owns(client)
	if err != nil {
		return err
	}
	if _, err := procLoopback(recorder.LocalAddr()); err != nil {
		return err
	}
	if _, err := procLoopback(recorder.RemoteAddr()); err != nil {
		return err
	}
	row := rustSocketEvidence{WorkerPID: w.peer.pid, Executable: w.peer.digest, Socket: socket, ProxySource: client.RemoteAddr().String(), Proxy: client.LocalAddr().String(), UpstreamSource: recorder.LocalAddr().String(), Upstream: recorder.RemoteAddr().String(), Authority: target}
	for _, other := range w.tunnels {
		if row.Socket == other.Socket || row.UpstreamSource == other.UpstreamSource {
			return errors.New("duplicate worker tunnel")
		}
	}
	w.tunnels = append(w.tunnels, row)
	return nil
}

func (w *rustTunnelWitness) accept(id int, conn net.Conn, sni string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	match := -1
	for i, t := range w.tunnels {
		if id <= 0 || t.Connection == id {
			w.failed = true
			return errors.New("duplicate recorder connection")
		}
		if conn != nil && t.UpstreamSource == conn.RemoteAddr().String() && t.Upstream == conn.LocalAddr().String() && t.Authority == sni+":443" && t.Connection == 0 {
			match = i
		}
	}
	if match < 0 {
		w.failed = true
		return errors.New("unwitnessed recorder connection")
	}
	w.tunnels[match].Connection = id
	return nil
}

// ids is the set of distinct product connection IDs observed in raw records.
// An unused tunnel must be explained separately before adopting this contract.
func (w *rustTunnelWitness) finish(ids map[int]bool) ([]rustSocketEvidence, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failed || len(ids) == 0 || len(w.tunnels) != len(ids) {
		return nil, errors.New("failed or incomplete tunnel coverage")
	}
	for _, row := range w.tunnels {
		if row.Connection == 0 || !ids[row.Connection] {
			return nil, errors.New("unmatched worker tunnel")
		}
	}
	return append([]rustSocketEvidence(nil), w.tunnels...), nil
}

// Every relayed session checks both peers, not only the startup probe.
func rustSocketOwner(socket *net.UnixConn, workerPID int) error {
	fd, err := socket.SyscallConn()
	if err != nil {
		return err
	}
	var cred *syscall.Ucred
	var cause error
	if err = fd.Control(func(value uintptr) {
		cred, cause = syscall.GetsockoptUcred(int(value), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return err
	}
	if cause != nil || cred == nil || int(cred.Pid) != workerPID || int(cred.Uid) != os.Geteuid() {
		return errors.New("unexpected private worker peer")
	}
	return nil
}
