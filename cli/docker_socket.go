package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/adrianliechti/roomette/vsock"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

// Docker clients use this Linux source even on Windows, where some (such
// as Testcontainers) give it a second leading slash.
func dockerSocketSource(source string) bool {
	return source == "/var/run/docker.sock" || source == "//var/run/docker.sock"
}

func (d *daemon) isDockerSocket(source string) bool {
	return dockerSocketSource(source) || d != nil && d.socket != "" && source == d.socket
}

// Only an explicit bind of the Docker socket grants API access. The
// destination can be any container path. Never open a host docker.sock
// at the conventional Linux path, which may belong to a different engine.
func (d *daemon) splitVolumes(mounts []volume) (files, sockets []volume) {
	for _, v := range mounts {
		if !v.named && d.isDockerSocket(v.source) {
			sockets = append(sockets, v)
		} else {
			files = append(files, v)
		}
	}
	return files, sockets
}

// mountDockerSocket starts a listener on this guest's own vsock device.
// The guest runs the relay before opening the container's streams, so the
// relay never inherits them. A read-only bind still gives full API access.
func (s *guestServices) mountDockerSocket(state string, d *daemon, mounts []volume, spec *specs.Spec) (string, error) {
	ln, err := s.sockets.Listen(0)
	if err != nil {
		return "", err
	}
	var serve func() error
	if d != nil {
		server := &http.Server{Handler: d.handler(), ReadHeaderTimeout: time.Minute, BaseContext: func(net.Listener) context.Context { return s.ctx }}
		serve = func() error {
			defer server.Close()
			return server.Serve(ln)
		}
	} else {
		// A standalone run has no API server. Connect only to Timmy's
		// default endpoint, independent of the host's Docker context.
		host := defaultDaemonHost(state)
		dial := func() (net.Conn, error) {
			ctx, cancel := context.WithTimeout(s.ctx, 5*time.Second)
			defer cancel()
			if pipe, ok := strings.CutPrefix(host, "npipe://"); ok {
				return dialPipe(ctx, pipe)
			}
			return (&net.Dialer{}).DialContext(ctx, "unix", strings.TrimPrefix(host, "unix://"))
		}
		c, err := dial()
		if err != nil {
			ln.Close()
			return "", fmt.Errorf("mount docker.sock: start timmy daemon at %s: %w", host, err)
		}
		c.Close()
		serve = func() error { return forwardDockerSocket(s.ctx, ln, dial) }
	}
	done := make(chan error, 1)
	s.pending = append(s.pending, done)
	go func() {
		defer close(done)
		defer context.AfterFunc(s.ctx, func() { ln.Close() })()
		if err := serve(); err != nil && s.ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
			s.cancel(fmt.Errorf("serve docker.sock: %w", err))
		}
	}()

	const socket = "/run/timmy-docker.sock"
	for _, v := range mounts {
		options := []string{"bind", "nosuid", "nodev"}
		if v.readonly {
			options = append(options, "ro")
		}
		spec.Mounts = append(spec.Mounts, specs.Mount{Destination: v.target, Type: "bind", Source: socket, Options: options})
	}
	user := spec.Process.User
	return fmt.Sprintf(`socat -t 60 UNIX-LISTEN:%s,fork,mode=0600,uid=%d,gid=%d VSOCK-CONNECT:%d:%d </dev/null &
relay=$!
while [ ! -S %s ]; do
    kill -0 "$relay" 2>/dev/null || { echo "Could not start the Docker socket" >&2; exit 1; }
    sleep 0.01
done
`, socket, user.UID, user.GID, vsock.Host, ln.Port(), socket), nil
}

// forwardDockerSocket relays the byte streams unchanged, including HTTP
// upgrades for attach and exec.
func forwardDockerSocket(ctx context.Context, ln net.Listener, dial func() (net.Conn, error)) error {
	for {
		guest, err := ln.Accept()
		if err != nil {
			return err
		}
		go func() {
			defer guest.Close()
			host, err := dial()
			if err != nil {
				return
			}
			defer host.Close()
			defer context.AfterFunc(ctx, func() { guest.Close(); host.Close() })()
			go func() {
				io.Copy(host, guest)
				closeWrite(host)
			}()
			io.Copy(guest, host)
		}()
	}
}
