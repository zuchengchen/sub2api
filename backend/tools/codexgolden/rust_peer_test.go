//go:build linux

package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Exercise real UDS peer credentials and TCP ownership in a subprocess.
// The child proves only the Linux observation method, never Rust acceptance.
func TestRustPeerKernelBinding(t *testing.T) {
	if path := os.Getenv("GOLDEN_TEST_PEER_SOCKET"); path != "" {
		control, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		defer control.Close()
		fmt.Println("READY")
		conn, err := control.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		proxy, err := net.DialTimeout("tcp4", os.Getenv("GOLDEN_TEST_PEER_PROXY"), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer proxy.Close()
		_, err = io.Copy(io.Discard, conn)
		if err != nil {
			t.Fatal(err)
		}
		return
	}
	getListener := func() *net.TCPListener {
		ln, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		if err := ln.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		return ln
	}
	ln := getListener()
	td, err := os.MkdirTemp("", "cx-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(td)
	path := filepath.Join(td, "s")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, self, "-test.run=^TestRustPeerKernelBinding$")
	child.Env = []string{"GOLDEN_TEST_PEER_SOCKET=" + path, "GOLDEN_TEST_PEER_PROXY=" + ln.Addr().String()}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if child.ProcessState == nil {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}()
	if ready, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || ready != "READY\n" {
		t.Fatal("missing child ready", ready, err)
	}
	ctl, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer ctl.Close()
	client, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := attestRustPeer(os.Getpid(), digest, ctl); err == nil {
		t.Fatal("accepted recording process")
	}
	if _, err := attestRustPeer(child.Process.Pid+1000, digest, ctl); err == nil {
		t.Fatal("accepted wrong worker PID")
	}
	if _, err := attestRustPeer(child.Process.Pid, strings.Repeat("0", 64), ctl); err == nil {
		t.Fatal("accepted wrong worker binary")
	}
	peer, err := attestRustPeer(child.Process.Pid, digest, ctl)
	if err != nil {
		t.Fatal(err)
	}
	connectPair := func(ln *net.TCPListener) (net.Conn, net.Conn) {
		local, err := net.DialTimeout("tcp4", ln.Addr().String(), 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = local.Close() })
		remote, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = remote.Close() })
		return local, remote
	}
	_, bypass := connectPair(ln)
	if _, err := peer.owns(bypass); err == nil {
		t.Fatal("accepted gateway socket bypass")
	}
	recorder := getListener()
	local, remote := connectPair(recorder)
	w := rustTunnelWitness{peer: peer}
	if err := w.connect("chatgpt.com:443", client, local); err != nil {
		t.Fatal(err)
	}
	if _, err := w.finish(map[int]bool{10: true}); err == nil {
		t.Fatal("accepted unbound tunnel")
	}
	if err := w.accept(10, remote, "chatgpt.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.finish(map[int]bool{10: true, 11: true}); err == nil {
		t.Fatal("accepted missing tunnel")
	}
	rows, err := w.finish(map[int]bool{10: true})
	if err != nil || len(rows) != 1 || rows[0].Connection != 10 || rows[0].Executable != digest {
		t.Fatal("missing proof", err)
	}
	if err := w.accept(10, remote, "chatgpt.com"); err == nil {
		t.Fatal("accepted duplicate connection")
	}
	if _, err := w.finish(map[int]bool{10: true}); err == nil {
		t.Fatal("swallowed duplicate")
	}
	other := rustTunnelWitness{peer: peer}
	if err := other.connect("auth.openai.com:443", client, local); err != nil {
		t.Fatal(err)
	}
	if err := other.accept(10, remote, "chatgpt.com"); err == nil {
		t.Fatal("accepted wrong SNI")
	}
	_ = ctl.Close()
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
	if peer.alive() {
		t.Fatal("dead peer accepted")
	}
}

func TestRustPeerProcFormat(t *testing.T) {
	header := "  sl local_address rem_address st tx_queue rx_queue tr tm->when retrnsmt uid timeout inode\n"
	row := " 1: 0100007F:0A01 0100007F:0A02 01 00000000:00000000 00:00000000 00000000 500 0 321 1\n"
	collision := strings.Replace(row, "0100007F:0A01", "0100007F:0A11", 1)
	parse := func(s string) (string, error) {
		return connectedInode([]byte(s), "0100007F:0A01", "0100007F:0A02", 500)
	}
	if got, err := parse(header + collision + row); err != nil || got != "321" {
		t.Fatal(got, err)
	}
	for _, s := range []string{header + collision, header + row + row, header + strings.TrimSpace(row), header + row + "\\\n", header + strings.Replace(row, " 01 ", " 02 ", 1), header + strings.Replace(row, " 500 ", " 501 ", 1), header + strings.Replace(row, " 321 ", " 0 ", 1), header + strings.Replace(row, " 321 ", " 2\\n1 ", 1)} {
		if _, err := parse(s); err == nil {
			t.Fatal("accepted invalid worker socket table")
		}
	}
}
