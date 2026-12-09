package cli

import (
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// pingDaemon serves the daemon's API on ln and asks it for /_ping over a
// connection that dial makes, as Docker's clients do for DOCKER_HOST.
func pingDaemon(t *testing.T, ln net.Listener, dial func(context.Context) (net.Conn, error)) {
	t.Helper()
	d := newDaemon(t.Context(), Command{Stdout: io.Discard, Stderr: io.Discard}, t.TempDir())
	srv := &http.Server{Handler: d.handler(), ReadHeaderTimeout: time.Minute}
	go srv.Serve(ln)
	defer srv.Close()
	client := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
	}}
	resp, err := client.Get("http://docker/_ping")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || string(body) != "OK" {
		t.Fatalf("ping: %d %q", resp.StatusCode, body)
	}
}

// The daemon listens where DOCKER_HOST names it: at a Unix socket, which
// Windows has too, that only the user may connect to; at a TCP address;
// and on Windows at a named pipe.
func TestListenDaemon(t *testing.T) {
	// A short directory: a socket's path has at most about 100 bytes.
	dir, err := os.MkdirTemp("", "timmy")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "state", "docker.sock")
	ln, err := listenDaemon("unix://" + sock)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(sock); err != nil {
		t.Errorf("socket: %v", err)
	} else if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Errorf("socket of mode %v, want 0600", info.Mode().Perm())
	}
	// Another daemon does not take the socket of one that runs.
	busy, err := listenDaemon("unix://" + sock)
	if err == nil || !strings.Contains(err.Error(), "a daemon listens at") {
		t.Errorf("a second daemon at the socket: %v", err)
	}
	if busy != nil {
		busy.Close()
	}
	dialSocket := func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}
	pingDaemon(t, ln, dialSocket)
	// It takes the socket that a daemon which ended without removing it
	// left.
	left, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	left.(*net.UnixListener).SetUnlinkOnClose(false)
	left.Close()
	if _, err := os.Lstat(sock); err != nil {
		t.Fatalf("the socket of a daemon that ended: %v", err)
	}
	ln, err = listenDaemon("unix://" + sock)
	if err != nil {
		t.Fatalf("a socket left by a daemon that ended: %v", err)
	}
	pingDaemon(t, ln, dialSocket)

	ln, err = listenDaemon("tcp://127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	pingDaemon(t, ln, func(ctx context.Context) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
	})

	for _, host := range []string{"docker.sock", "unix://", "tcp://", "ssh://host", "fd://"} {
		if ln, err := listenDaemon(host); err == nil {
			ln.Close()
			t.Errorf("listened at %q", host)
		}
	}

	pipe := "//./pipe/timmy-test-" + rand.Text()
	ln, err = listenDaemon("npipe://" + pipe)
	if runtime.GOOS != "windows" {
		if err == nil || !strings.Contains(err.Error(), "named pipes are Windows's") {
			t.Errorf("a named pipe on %s: %v", runtime.GOOS, err)
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	// The client's handle tells the pipe's DACL: go-winio's listener keeps
	// its first instance busy, so the pipe has a free one only while the
	// daemon accepts.
	pingDaemon(t, ln, func(ctx context.Context) (net.Conn, error) {
		conn, err := dialPipe(ctx, pipe)
		if err == nil {
			if err = pipePrivate(conn); err != nil {
				conn.Close()
			}
		}
		return conn, err
	})
}

// The daemon's default is a socket in the state directory, and on Windows
// a named pipe, as Docker Desktop's.
func TestDefaultDaemonHost(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	want := "unix://" + filepath.Join(state, "docker.sock")
	if runtime.GOOS == "windows" {
		want = "npipe:////./pipe/timmy"
	}
	if got := defaultDaemonHost(state); got != want {
		t.Errorf("default host %q, want %q", got, want)
	}
}
