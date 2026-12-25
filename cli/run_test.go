package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/roomette"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
)

func parseRun(args []string, help io.Writer, name string) (runOptions, error) {
	cmd, err := (Command{Name: name, Stdout: help}).app().Parse(append([]string{"run"}, args...))
	if err != nil {
		return runOptions{}, err
	}
	return runOptionsFrom(cmd)
}

func TestRunDockerArguments(t *testing.T) {
	o, err := parseRun([]string{
		"--rm", "-itp8080:80", "-eNAME=a,b", "--workdir=/tmp", "--cwd=/work",
		`--cap-add="CHOWN",NET_RAW`, "--cap-add=SYS_BOOT", "--cap-drop=", "--entrypoint=",
		"alpine", "--help", "", "--", "-it",
	}, io.Discard, "timmy")
	if err != nil {
		t.Fatal(err)
	}
	if !o.interactive || !o.tty || !slices.Equal(o.ports, []publishedPort{{"tcp", "0.0.0.0:8080", 80}}) ||
		!slices.Contains(o.env, "NAME=a,b") || o.workdir != "/work" {
		t.Errorf("unexpected options: %+v", o)
	}
	if !slices.Equal(o.capAdd, []string{"CHOWN", "NET_RAW", "SYS_BOOT"}) || o.capDrop == nil || len(o.capDrop) != 0 {
		t.Errorf("cap-add %#v, cap-drop %#v", o.capAdd, o.capDrop)
	}
	if o.entrypoint == nil || len(o.entrypoint) != 0 || !slices.Equal(o.command, []string{"--help", "", "--", "-it"}) {
		t.Errorf("entrypoint %#v, command %q", o.entrypoint, o.command)
	}
}

func TestRunOptions(t *testing.T) {
	o, err := parseRun([]string{"-p", "8080:80", "--publish", "127.0.0.1:5353:53/udp", "-v", "data:/data", "-v", "./config:/etc/config:ro", "app", "-p", "--flag"}, io.Discard, "timmy")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(o.ports, []publishedPort{{"tcp", "0.0.0.0:8080", 80}, {"udp", "127.0.0.1:5353", 53}}) || !o.volumes[0].named || !o.volumes[1].readonly || !slices.Equal(o.command, []string{"-p", "--flag"}) {
		t.Fatalf("%+v", o)
	}
	// The container's localhost is the host's unless it has a network of
	// its own.
	if !o.loopback {
		t.Fatal("a container without --network does not share the host's localhost")
	}
	for network, policy := range map[string]roomette.NetworkPolicy{
		"host": roomette.NetworkDefault, "private": roomette.NetworkDefault,
		"isolated": roomette.NetworkIsolated, "public-only": roomette.NetworkPublicOnly,
	} {
		for _, flag := range []string{"--network", "--net"} {
			if o, err := parseRun([]string{flag, network, "app"}, io.Discard, "timmy"); err != nil || o.loopback != (network == "host") || o.policy != policy {
				t.Errorf("%s %s: loopback %v, policy %v, %v", flag, network, o.loopback, o.policy, err)
			}
		}
	}
	for _, args := range [][]string{{"-p", "8080:65536", "app"}, {"-p", "host:80:80", "app"}, {"-p", "1:2/sctp", "app"}, {"-v", "foo:data", "app"}, {"-v", "foo:/data", "-v", "bar:/data", "app"},
		{"--network", "bridge", "app"}, {"--network", "", "app"}, {"--i", "app"}, {`--cap-add="CHOWN`, "app"}} {
		if _, err := parseRun(args, io.Discard, "timmy"); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestRunEnvironment(t *testing.T) {
	t.Setenv("TIMMY_ENV_HOST", "from host")
	t.Setenv("TIMMY_ENV_EMPTY", "")
	t.Setenv("TIMMY_ENV_PRIVATE", "host only")
	t.Setenv("TIMMY_ENV_MISSING", "")
	if err := os.Unsetenv("TIMMY_ENV_MISSING"); err != nil {
		t.Fatal(err)
	}
	// The host's proxy server, which the image's setting overrides.
	for _, name := range []string{"http", "https", "ftp", "all", "no"} {
		t.Setenv(name+"_proxy", "")
		t.Setenv(strings.ToUpper(name)+"_PROXY", "")
	}
	t.Setenv("http_proxy", "http://127.0.0.1:3128")
	proxies := roomette.Proxies(os.Environ())
	dir := t.TempDir()
	base := filepath.Join(dir, "base.env")
	local := filepath.Join(dir, "local.env")
	if err := os.WriteFile(base, []byte("# settings\r\nFROM_FILE=first\r\nMODE=file\r\nTIMMY_ENV_HOST\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(local, []byte("FROM_FILE=second\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{
		"-t", "-e", "MODE=first", "--env", "MODE=last, literal=$x",
		"-eTIMMY_ENV_EMPTY", "-e", "EMPTY=", "-e", "TIMMY_ENV_MISSING",
		"--env-file", base, "--env-file", local, "alpine", "env", "-e",
	}
	o, err := parseRun(args, io.Discard, "timmy")
	if err != nil {
		t.Fatal(err)
	}
	c := v1.Config{Env: []string{"PATH=/bin", "MODE=image", "TIMMY_ENV_EMPTY=image", "TIMMY_ENV_MISSING=image", "KEEP=image", "HTTP_PROXY=http://image.example"}}
	spec, err := containerSpec(c, o, imageAccounts{})
	if err != nil {
		t.Fatal(err)
	}
	got := slices.Sorted(slices.Values(spec.Process.Env))
	want := []string{"EMPTY=", "FROM_FILE=second", "HTTP_PROXY=http://image.example", "KEEP=image", "MODE=last, literal=$x", "PATH=/bin", "TERM=xterm", "TIMMY_ENV_EMPTY=", "TIMMY_ENV_HOST=from host",
		"http_proxy=http://" + roomette.HostIP + ":3128", proxies[2], proxies[3]}
	slices.Sort(want)
	if !slices.Equal(got, want) || !slices.Equal(spec.Process.Args, []string{"env", "-e"}) {
		t.Fatalf("container process got env %q and args %q", got, spec.Process.Args)
	}
	for _, policy := range []roomette.NetworkPolicy{roomette.NetworkIsolated, roomette.NetworkPublicOnly} {
		o.policy = policy
		spec, err := containerSpec(c, o, imageAccounts{})
		if err != nil {
			t.Fatal(err)
		}
		env := spec.Process.Env
		if !slices.Contains(env, "HTTP_PROXY=http://image.example") || slices.ContainsFunc(env, func(kv string) bool {
			return strings.HasPrefix(kv, "http_proxy=") || strings.HasPrefix(strings.ToLower(kv), "no_proxy=")
		}) {
			t.Errorf("proxy variables with policy %d: %q", policy, env)
		}
	}
	if env := containerEnv(nil, []string{"PATH", "TERM"}, true); len(env) != 0 {
		t.Fatalf("explicitly unset defaults reappeared: %q", env)
	}
}

func TestRunEnvironmentErrors(t *testing.T) {
	for _, flags := range [][]string{{"-e", ""}, {"--env", "=value"}, {"-e", "KEY=a\x00b"}, {"--env-file", filepath.Join(t.TempDir(), "missing")}} {
		if _, err := parseRun(append(flags, "app"), io.Discard, "timmy"); err == nil {
			t.Errorf("accepted %q", flags)
		}
	}
}

func TestRunInteractiveFlags(t *testing.T) {
	for _, flags := range [][]string{{"-it"}, {"-ti"}, {"--interactive", "--tty"}} {
		args := append(slices.Clone(flags), "--rm", "alpine", "-i")
		o, err := parseRun(args, io.Discard, "timmy")
		if err != nil || !o.tty || !o.interactive || !slices.Equal(o.command, []string{"-i"}) {
			t.Fatalf("parse %v: %+v (%v)", args, o, err)
		}
	}
}

func testGuestStdio(t *testing.T, tag string) {
	input, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	if _, err = writer.Write([]byte("first\nsecond\x00last")); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	for _, tc := range []struct{ flag, command, out, errOut string }{
		{"-i", "echo-input", "first\nsecond\x00last", "separate stderr"},
		{"-t", "tty", "tty stdout and stderr", ""},
	} {
		var stdout, stderr bytes.Buffer
		cmd := Command{Stdin: input, Stdout: &stdout, Stderr: &stderr}
		if err := cmd.Run(t.Context(), []string{"run", tc.flag, tag, "/probe", tc.command}); err != nil {
			t.Fatalf("%s: %v (%s)", tc.flag, err, &stderr)
		}
		if stdout.String() != tc.out || stderr.String() != tc.errOut {
			t.Fatalf("%s: stdout %q, stderr %q", tc.flag, &stdout, &stderr)
		}
	}
	in, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	_, err = io.WriteString(w, "shared stdout")
	w.Close()
	if err != nil {
		t.Fatal(err)
	}
	var combined bytes.Buffer
	cmd := Command{Stdin: in, Stdout: &combined, Stderr: &combined}
	if err := cmd.Run(t.Context(), []string{"run", "-i", tag, "/probe", "echo-input"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(combined.String(), "shared stdout") || !strings.Contains(combined.String(), "separate stderr") {
		t.Errorf("combined output: %q", &combined)
	}
}

func TestRunPullOnLocalMiss(t *testing.T) {
	testRegistry(t)
	img, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{Architecture: "arm64", OS: "linux", Config: v1.Config{Cmd: []string{"hello"}}})
	if err != nil {
		t.Fatal(err)
	}
	const tag = "registry.example.test/run:latest"
	digest, err := img.Digest()
	if err != nil {
		t.Fatal(err)
	}
	if err = (Command{Stdout: io.Discard, Stderr: io.Discard}).pushTags(t.Context(), img, digest, []string{tag}); err != nil {
		t.Fatal(err)
	}
	ref := name.MustParseReference(tag)
	for _, s := range []string{tag, ref.Context().Digest(digest.String()).Name()} {
		o, err := parseRun([]string{s}, io.Discard, "timmy")
		if err != nil {
			t.Fatal(err)
		}
		got, err := (Command{Stderr: io.Discard}).resolveRunImage(t.Context(), t.TempDir(), o)
		if err != nil {
			t.Fatal(err)
		}
		if d, err := got.Digest(); err != nil || d != digest {
			t.Fatalf("got %s (%v)", d, err)
		}
	}
}

// sizeOf reads what /probe resources printed: the CPUs that the container
// has and its kernel's memory.
func sizeOf(out string) (cpus int, kB int64, err error) {
	_, err = fmt.Sscanf(out, "%d CPUs %d kB", &cpus, &kB)
	return cpus, kB, err
}

// hasSize reports whether a guest that the probe found to have cpus and
// kB of memory is one of size. Its kernel keeps a little of the memory.
func hasSize(cpus int, kB int64, size guestSize) bool {
	return cpus == size.cpus && kB<<10 <= size.memory && kB<<10 > size.memory/10*9
}

// A container's guest has the CPUs and the memory that run asks for, and by
// default those of containerSize.
func testGuestResources(t *testing.T, tag string) {
	for _, tc := range []struct {
		args []string
		want guestSize
	}{
		{[]string{"--cpus", "2", "--memory", "1g"}, guestSize{cpus: 2, memory: 1 << 30}},
		{[]string{"--cpus", "0.5", "--memory", "300m"}, guestSize{cpus: 1, memory: 300 << 20}},
		{nil, containerSize},
	} {
		var stdout, stderr bytes.Buffer
		args := append(append([]string{"run"}, tc.args...), tag, "/probe", "resources")
		err := (Command{Stdout: &stdout, Stderr: &stderr}).Run(t.Context(), args)
		cpus, kB, e := sizeOf(stdout.String())
		if err != nil || e != nil || !hasSize(cpus, kB, tc.want) {
			t.Fatalf("%v: %v, stdout %q, stderr %q", tc.args, err, &stdout, &stderr)
		}
	}
}

func testGuestRun(t *testing.T, tag string) {
	dir := t.TempDir()
	input := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(input, []byte("host input"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, arch := range []string{"arm64", "amd64"} {
		var stdout, stderr bytes.Buffer
		cmd := Command{Stdout: &stdout, Stderr: &stderr}
		err := cmd.Run(t.Context(), []string{"run", "--platform", "linux/" + arch, "-v", dir + ":/work", "-v", input + ":/input:ro", tag, "/probe", "mounts"})
		var status ExitStatus
		if !errors.As(err, &status) || status.ExitCode() != 23 || stdout.String() != arch+" stdout\n" || stderr.String() != arch+" stderr\n" {
			t.Fatalf("run %s: %v, stdout %q, stderr %q", arch, err, stdout.String(), stderr.String())
		}
		result, err := os.ReadFile(filepath.Join(dir, arch))
		if err != nil || string(result) != "host input" {
			t.Fatalf("bind mount %s: %q (%v)", arch, result, err)
		}
	}
}

// On hosts that can bind loopback sockets, verify published host ports all
// the way through to an actual TCP and UDP server inside the container. The
// container has a network of its own, so the published ports are the only
// way to it.
func testGuestPublish(t *testing.T, tag string) {
	tcp, err := net.Listen("tcp4", "127.0.0.1:0")
	if errors.Is(err, os.ErrPermission) {
		t.Skipf("host denies TCP listeners: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	tcpAddr := tcp.Addr().String()
	udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
	tcp.Close()
	if errors.Is(err, os.ErrPermission) {
		t.Skipf("host denies UDP listeners: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	udpAddr := udp.LocalAddr().String()
	udp.Close()
	o, err := parseRun([]string{"--network", "private", "-p", tcpAddr + ":8042", "-p", udpAddr + ":8043/udp", tag, "/probe", "serve"}, io.Discard, "timmy")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	done := make(chan error, 1)
	var logs bytes.Buffer
	// Separate stderr from stdout, which drives the readiness handshake.
	r, w := io.Pipe()
	go func() {
		err := (Command{Stdout: w, Stderr: &logs}).runContainer(ctx, o)
		w.CloseWithError(err)
		done <- err
		close(done)
	}()
	defer func() { cancel(); r.Close(); <-done }()
	var ready string
	if _, err = fmt.Fscanln(r, &ready); err != nil || ready != "listening" {
		t.Fatalf("starting guest: %q, %v", ready, err)
	}
	for _, endpoint := range []struct{ proto, addr string }{{"tcp", tcpAddr}, {"udp", udpAddr}} {
		conn, err := net.DialTimeout(endpoint.proto, endpoint.addr, 10*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		conn.SetDeadline(time.Now().Add(10 * time.Second))
		_, err = conn.Write([]byte("ping"))
		var reply [4]byte
		if err == nil {
			_, err = io.ReadFull(conn, reply[:])
		}
		conn.Close()
		if err != nil || string(reply[:]) != "pong" {
			t.Fatalf("%s echo: %q (%v)", endpoint.proto, reply, err)
		}
	}
	if err = <-done; err != nil {
		t.Fatalf("%v: %s", err, &logs)
	}
}

// A container shares the host's localhost unless it has a network of its
// own. The host reaches what the container listens on at its own 127.0.0.1,
// TCP and UDP, at the same ports and with nothing published, and the
// container reaches a server on the host's loopback at its own. With a
// network of its own it does not.
func testGuestLocalhost(t *testing.T, tag string) {
	onHost, err := net.Listen("tcp4", "127.0.0.1:0")
	if errors.Is(err, os.ErrPermission) {
		t.Skipf("host denies TCP listeners: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	defer onHost.Close()
	go func() {
		for {
			conn, err := onHost.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				var request [4]byte
				if _, err := io.ReadFull(conn, request[:]); err == nil && string(request[:]) == "ping" {
					conn.Write([]byte("pong"))
				}
			}()
		}
	}()
	// Ports that are free on the host for both, below the ones that a
	// system gives to sockets which ask for none: a container's UDP port
	// from there on is not shared.
	var ports []string
	for port := 21000 + rand.IntN(5000); len(ports) < 2 && port < 32768; port++ {
		address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
		ln, err := net.Listen("tcp4", address)
		if err != nil {
			continue
		}
		conn, err := net.ListenPacket("udp4", address)
		ln.Close()
		if err != nil {
			continue
		}
		conn.Close()
		ports = append(ports, strconv.Itoa(port))
	}
	if len(ports) < 2 {
		t.Fatal("no free ports on the host's loopback")
	}
	o, err := parseRun([]string{tag, "/probe", "serve", ports[0], ports[1]}, io.Discard, "timmy")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	done := make(chan error, 1)
	var logs bytes.Buffer
	r, w := io.Pipe()
	go func() {
		err := (Command{Stdout: w, Stderr: &logs}).runContainer(ctx, o)
		w.CloseWithError(err)
		done <- err
		close(done)
	}()
	defer func() { cancel(); r.Close(); <-done }()
	var ready string
	if _, err = fmt.Fscanln(r, &ready); err != nil || ready != "listening" {
		t.Fatalf("starting guest: %q, %v", ready, err)
	}
	// The container's ports are the host's within about a second.
	for _, endpoint := range []struct{ proto, port string }{{"tcp", ports[0]}, {"udp", ports[1]}} {
		var reply [4]byte
		var err error
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
			var conn net.Conn
			if conn, err = net.DialTimeout(endpoint.proto, net.JoinHostPort("127.0.0.1", endpoint.port), time.Second); err != nil {
				continue
			}
			conn.SetDeadline(time.Now().Add(2 * time.Second))
			if _, err = conn.Write([]byte("ping")); err == nil {
				_, err = io.ReadFull(conn, reply[:])
			}
			conn.Close()
			if err == nil {
				break
			}
		}
		if err != nil || string(reply[:]) != "pong" {
			t.Fatalf("%s on the host's localhost: %q (%v): %s", endpoint.proto, reply, err, &logs)
		}
	}
	if err = <-done; err != nil {
		t.Fatalf("%v: %s", err, &logs)
	}
	if conn, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", ports[0]), time.Second); err == nil {
		conn.Close()
		t.Errorf("port %s is still open on the host after the container", ports[0])
	}

	// The other direction.
	address := onHost.Addr().String()
	var stdout, stderr bytes.Buffer
	if err := (Command{Stdout: &stdout, Stderr: &stderr}).Run(t.Context(), []string{"run", tag, "/probe", "call", address}); err != nil || stdout.String() != "pong from "+address+"\n" {
		t.Fatalf("the host's server from a container: %q, %v: %s", &stdout, err, &stderr)
	}
	stdout.Reset()
	stderr.Reset()
	if err := (Command{Stdout: &stdout, Stderr: &stderr}).Run(t.Context(), []string{"run", "--network", "private", tag, "/probe", "refused", address}); err != nil || stdout.String() != "refused at "+address+"\n" {
		t.Fatalf("the host's server from a container with a network of its own: %q, %v: %s", &stdout, err, &stderr)
	}
	// A private network still reaches the host alias. Restricted ones
	// reach neither the shared localhost nor the host alias.
	_, port, _ := net.SplitHostPort(address)
	alias := net.JoinHostPort(roomette.HostIP, port)
	for _, mode := range []string{"isolated", "public-only"} {
		stdout.Reset()
		stderr.Reset()
		args := []string{"run", "--network", mode, tag, "/probe", "refused", address, alias}
		want := "refused at " + address + "\nrefused at " + alias + "\n"
		if err := (Command{Stdout: &stdout, Stderr: &stderr}).Run(t.Context(), args); err != nil || stdout.String() != want {
			t.Fatalf("%s: %q, %v: %s", mode, &stdout, err, &stderr)
		}
	}
}
