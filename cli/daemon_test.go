package cli

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adrianliechti/roomette"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/image"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/system"
	dockervolume "github.com/moby/moby/api/types/volume"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

// fakeGuests run the daemon's containers without guests. A container's
// command, and an exec's, is one of a few that fakeProcess knows.
type fakeGuests struct {
	mu   sync.Mutex
	runs []runOptions
}

func (f *fakeGuests) run(ctx context.Context, o runOptions, stdout, stderr io.Writer, started func(runningGuest)) error {
	f.mu.Lock()
	f.runs = append(f.runs, o)
	f.mu.Unlock()
	g := &fakeGuest{o: o, signals: make(chan string, 8)}
	started(g)
	args := append(slices.Clone(o.entrypoint), o.command...)
	code := fakeProcess(ctx, args, fakeIO{
		env: o.env, stdin: o.input, stdout: stdout, stderr: stderr,
		signals: g.signals, console: o.console, resize: o.resize,
	})
	if code != 0 {
		return ExitStatus(code)
	}
	return nil
}

// last is the options of the latest run.
func (f *fakeGuests) last() runOptions {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runs[len(f.runs)-1]
}

func (f *fakeGuests) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.runs)
}

// fakeGuest is the runningGuest of a fake run.
type fakeGuest struct {
	o       runOptions
	signals chan string

	mu    sync.Mutex
	execs []specs.Process
}

func (g *fakeGuest) signal(name string) bool {
	select {
	case g.signals <- name:
		return true
	default:
		return false
	}
}

func (g *fakeGuest) exec(ctx context.Context, p guestProcess) (int, error) {
	g.mu.Lock()
	g.execs = append(g.execs, *p.process)
	g.mu.Unlock()
	if p.started != nil {
		p.started()
	}
	return fakeProcess(ctx, p.process.Args, fakeIO{
		env: p.process.Env, stdin: p.stdin, stdout: cmp.Or[io.Writer](p.stdout, io.Discard),
		stderr: cmp.Or[io.Writer](p.stderr, io.Discard), signals: p.signals,
	}), nil
}

func (g *fakeGuest) process() specs.Process {
	return specs.Process{Args: append(slices.Clone(g.o.entrypoint), g.o.command...), Env: g.o.env, Cwd: cmp.Or(g.o.workdir, "/")}
}

func (g *fakeGuest) user(name string) (specs.User, error) {
	if name == "nobody" {
		return specs.User{UID: 65534, GID: 65534}, nil
	}
	return specs.User{}, fmt.Errorf("unable to find user %s: no matching entries in passwd file", name)
}

type fakeIO struct {
	env            []string
	stdin          io.Reader
	stdout, stderr io.Writer
	signals        <-chan string
	console        specs.Box
	resize         <-chan specs.Box
}

// fakeProcess runs a command of the fake guests and returns its exit code:
// echo and warn print their arguments to stdout and stderr, exit exits with
// its argument, cat copies its input, env prints its environment, size
// prints its terminal's sizes until a signal, and serve runs until a
// signal ends it, which with stubborn only SIGKILL does.
func fakeProcess(ctx context.Context, args []string, io_ fakeIO) int {
	if len(args) == 0 {
		return 127
	}
	switch args[0] {
	case "echo":
		fmt.Fprintln(io_.stdout, strings.Join(args[1:], " "))
	case "warn":
		fmt.Fprintln(io_.stderr, strings.Join(args[1:], " "))
	case "exit":
		code, _ := strconv.Atoi(args[1])
		return code
	case "cat":
		if io_.stdin != nil {
			io.Copy(io_.stdout, io_.stdin)
		}
	case "env":
		for _, e := range io_.env {
			fmt.Fprintln(io_.stdout, e)
		}
	case "size", "serve":
		if args[0] == "size" {
			fmt.Fprintf(io_.stdout, "%dx%d\n", io_.console.Height, io_.console.Width)
		}
		stubborn := slices.Contains(args, "stubborn")
		for {
			select {
			case <-ctx.Done():
				return 137
			case box := <-io_.resize:
				fmt.Fprintf(io_.stdout, "%dx%d\n", box.Height, box.Width)
			case s := <-io_.signals:
				fmt.Fprintln(io_.stdout, "signal", s)
				switch {
				case s == "SIGKILL":
					return 137
				case !stubborn && (s == "SIGTERM" || s == "SIGINT" || s == "SIGQUIT"):
					return 0
				}
			}
		}
	default:
		fmt.Fprintf(io_.stderr, "%s: not found\n", args[0])
		return 127
	}
	return 0
}

// testDaemon is a daemon whose containers are fake, behind a server of
// its API.
type testDaemon struct {
	t      *testing.T
	d      *daemon
	url    string // With the version that clients put first.
	addr   string
	guests *fakeGuests
	close  func()
}

func newTestDaemon(t *testing.T, state string) *testDaemon {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	d := newDaemon(ctx, Command{Stdout: io.Discard, Stderr: io.Discard}, state)
	guests := &fakeGuests{}
	d.run = guests.run
	if err := d.load(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(d.handler())
	td := &testDaemon{t: t, d: d, url: srv.URL + "/v" + apiVersion, addr: srv.Listener.Addr().String(), guests: guests}
	var once sync.Once
	td.close = func() {
		once.Do(func() {
			d.shutdown()
			cancel()
			srv.Close()
		})
	}
	t.Cleanup(td.close)
	return td
}

// send sends a request, with body as JSON unless it is a reader.
func (td *testDaemon) send(method, path string, body any, header http.Header) *http.Response {
	td.t.Helper()
	var r io.Reader
	switch b := body.(type) {
	case nil:
	case io.Reader:
		r = b
	default:
		data, err := json.Marshal(body)
		if err != nil {
			td.t.Fatal(err)
		}
		r = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(td.t.Context(), method, td.url+path, r)
	if err != nil {
		td.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		td.t.Fatalf("%s %s: %v", method, path, err)
	}
	return resp
}

// call sends a request and decodes its answer into out. It returns the
// status, and the message of an error.
func (td *testDaemon) call(method, path string, body, out any) (int, string) {
	td.t.Helper()
	resp := td.send(method, path, body, nil)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		td.t.Fatal(err)
	}
	if resp.StatusCode >= 400 {
		var e struct{ Message string }
		json.Unmarshal(data, &e)
		return resp.StatusCode, e.Message
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			td.t.Fatalf("%s %s: %v in %s", method, path, err, data)
		}
	}
	return resp.StatusCode, ""
}

func (td *testDaemon) must(method, path string, body, out any) {
	td.t.Helper()
	if status, message := td.call(method, path, body, out); status >= 300 && status != http.StatusNotModified {
		td.t.Fatalf("%s %s: %d %s", method, path, status, message)
	}
}

// expect sends a request that must fail with status.
func (td *testDaemon) expect(status int, method, path string, body any) string {
	td.t.Helper()
	got, message := td.call(method, path, body, nil)
	if got != status {
		td.t.Fatalf("%s %s: %d %q, expected %d", method, path, got, message, status)
	}
	return message
}

// The image of the tests, in the test registry.
const fakeImage = "registry.example.test/fake:v1"

// pullImage pushes an image to the test registry, and pulls it with the
// daemon as docker pull does, with the client's credentials.
func (td *testDaemon) pullImage() {
	t := td.t
	t.Helper()
	layer, err := random.Layer(256, "application/vnd.oci.image.layer.v1.tar+gzip")
	if err != nil {
		t.Fatal(err)
	}
	img, err := mutate.Config(testImage(t, hostPlatform().Architecture, layer), v1.Config{
		Cmd: []string{"serve"}, Env: []string{"PATH=/bin", "FROM_IMAGE=1"}, WorkingDir: "/app",
		Labels: map[string]string{"from": "image"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := (Command{Stdout: io.Discard, Stderr: io.Discard}).pushTags(t.Context(), img, mustDigest(t, img), []string{fakeImage}); err != nil {
		t.Fatal(err)
	}
	auth := base64.URLEncoding.EncodeToString([]byte(`{"username":"test","password":"password","serveraddress":"registry.example.test"}`))
	resp := td.send("POST", "/images/create?fromImage=registry.example.test/fake&tag=v1", nil, http.Header{"X-Registry-Auth": {auth}})
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || bytes.Contains(data, []byte(`"error"`)) || !bytes.Contains(data, []byte("Digest: "+mustDigest(t, img).String())) {
		t.Fatalf("pull: %d %s", resp.StatusCode, data)
	}
}

// create creates a container of the test image, without a network unless
// host says otherwise.
func (td *testDaemon) create(name string, cfg container.Config, host container.HostConfig) string {
	td.t.Helper()
	cfg.Image = cmp.Or(cfg.Image, fakeImage)
	host.NetworkMode = cmp.Or(host.NetworkMode, "none")
	var resp container.CreateResponse
	td.must("POST", "/containers/create?name="+name, container.CreateRequest{Config: &cfg, HostConfig: &host}, &resp)
	if len(resp.ID) != 64 {
		td.t.Fatalf("create %s: %+v", name, resp)
	}
	return resp.ID
}

func (td *testDaemon) inspect(id string) container.InspectResponse {
	td.t.Helper()
	var c container.InspectResponse
	td.must("GET", "/containers/"+id+"/json", nil, &c)
	return c
}

// wait waits for a container to stop, and returns its exit code.
func (td *testDaemon) wait(id string) int64 {
	td.t.Helper()
	var resp container.WaitResponse
	td.must("POST", "/containers/"+id+"/wait", nil, &resp)
	return resp.StatusCode
}

// logs returns what a container wrote to stdout and stderr.
func (td *testDaemon) logs(id string) (string, string) {
	td.t.Helper()
	resp := td.send("GET", "/containers/"+id+"/logs?stdout=1&stderr=1", nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		td.t.Fatalf("logs %s: %d", id, resp.StatusCode)
	}
	return demux(td.t, resp.Body)
}

// eventually waits until done says yes.
func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(time.Minute); !done(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// hijack sends a request that takes its connection, as docker attach and
// exec do, and returns the connection with what the daemon sent after its
// answer.
func (td *testDaemon) hijack(path string, body any) (*net.TCPConn, *bufio.Reader) {
	td.t.Helper()
	conn, err := net.Dial("tcp", td.addr)
	if err != nil {
		td.t.Fatal(err)
	}
	td.t.Cleanup(func() { conn.Close() })
	var data []byte
	if body != nil {
		data, _ = json.Marshal(body)
	}
	req, err := http.NewRequest("POST", td.url+path, bytes.NewReader(data))
	if err != nil {
		td.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	if err := req.Write(conn); err != nil {
		td.t.Fatal(err)
	}
	r := bufio.NewReader(conn)
	resp, err := http.ReadResponse(r, req)
	if err != nil {
		td.t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols || resp.Header.Get("Upgrade") != "tcp" {
		message, _ := io.ReadAll(resp.Body)
		td.t.Fatalf("%s: %d %s", path, resp.StatusCode, message)
	}
	return conn.(*net.TCPConn), r
}

// demux splits a multiplexed stream into what it has of stdout and of
// stderr.
func demux(t *testing.T, r io.Reader) (string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	for {
		var header [8]byte
		if _, err := io.ReadFull(r, header[:]); err == io.EOF {
			return stdout.String(), stderr.String()
		} else if err != nil {
			t.Fatalf("frame: %v", err)
		}
		w := &stdout
		switch header[0] {
		case streamStdout:
		case streamStderr:
			w = &stderr
		default:
			t.Fatalf("frame of stream %d", header[0])
		}
		if _, err := io.CopyN(w, r, int64(binary.BigEndian.Uint32(header[4:]))); err != nil {
			t.Fatalf("frame: %v", err)
		}
	}
}

// exitCode is an exec's exit code, or -1 before it has one.
func exitCode(e container.ExecInspectResponse) int {
	if e.ExitCode == nil {
		return -1
	}
	return *e.ExitCode
}

func filterQuery(f map[string][]string) string {
	data, _ := json.Marshal(f)
	return url.QueryEscape(string(data))
}

func TestDaemonSystem(t *testing.T) {
	td := newTestDaemon(t, t.TempDir())
	resp := td.send("GET", "/_ping", nil, nil)
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "OK" || resp.Header.Get("Api-Version") != apiVersion || resp.Header.Get("Ostype") != "linux" {
		t.Fatalf("ping: %d %q %v", resp.StatusCode, body, resp.Header)
	}
	if resp := td.send("HEAD", "/_ping", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("ping with HEAD: %d", resp.StatusCode)
	}
	var version system.VersionResponse
	td.must("GET", "/version", nil, &version)
	if version.APIVersion != apiVersion || version.MinAPIVersion != apiMinVersion || version.Os != "linux" {
		t.Fatalf("version: %+v", version)
	}
	// A path without a version is the latest's, and one too old is refused.
	base := strings.TrimSuffix(td.url, "/v"+apiVersion)
	for path, status := range map[string]int{"/version": http.StatusOK, "/v1.12/version": http.StatusBadRequest} {
		resp, err := http.Get(base + path)
		if err != nil || resp.StatusCode != status {
			t.Fatalf("%s: %v %v", path, resp.Status, err)
		}
		resp.Body.Close()
	}
	var info system.Info
	td.must("GET", "/info", nil, &info)
	if info.OSType != "linux" || info.Containers != 0 || info.NCPU == 0 || info.ID == "" {
		t.Fatalf("info: %+v", info)
	}
	if message := td.expect(http.StatusNotImplemented, "POST", "/containers/x/pause", nil); !strings.Contains(message, "not supported by timmy") {
		t.Fatalf("pause: %q", message)
	}
	td.expect(http.StatusNotFound, "GET", "/nothing", nil)
}

func TestDaemonContainers(t *testing.T) {
	testRegistry(t)
	td := newTestDaemon(t, t.TempDir())
	since := time.Now()
	td.pullImage()

	id := td.create("hello", container.Config{Cmd: []string{"echo", "hello", "world"}, Env: []string{"FROM_IMAGE=2"}, Labels: map[string]string{"app": "demo"}}, container.HostConfig{})
	td.expect(http.StatusConflict, "POST", "/containers/create?name=hello", container.CreateRequest{Config: &container.Config{Image: fakeImage}})
	td.expect(http.StatusNotFound, "POST", "/containers/create", container.CreateRequest{Config: &container.Config{Image: "missing"}})
	c := td.inspect("hello")
	if c.ID != id || c.Name != "/hello" || c.State.Status != container.StateCreated || c.Config.WorkingDir != "/app" ||
		!slices.Equal(c.Config.Env, []string{"PATH=/bin", "FROM_IMAGE=2"}) || c.Config.Labels["from"] != "image" || c.Config.Labels["app"] != "demo" {
		t.Fatalf("created: %+v %+v", c, c.Config)
	}

	// As docker run does: wait for the next exit, which the answer's
	// header says has begun, then start.
	waiting := td.send("POST", "/containers/"+id[:12]+"/wait?condition=next-exit", nil, nil)
	td.must("POST", "/containers/hello/start", nil, nil)
	var exit container.WaitResponse
	if err := json.NewDecoder(waiting.Body).Decode(&exit); err != nil || exit.StatusCode != 0 {
		t.Fatalf("wait: %+v %v", exit, err)
	}
	waiting.Body.Close()
	if stdout, stderr := td.logs("hello"); stdout != "hello world\n" || stderr != "" {
		t.Fatalf("logs: %q %q", stdout, stderr)
	}
	o := td.guests.last()
	if !o.offline || o.network != nil || !slices.Contains(o.env, "HOSTNAME="+id[:12]) || o.workdir != "/app" || o.dir != filepath.Join(td.d.state, "containers", id) {
		t.Fatalf("run options: %+v", o)
	}
	c = td.inspect(id)
	if c.State.Status != container.StateExited || c.State.ExitCode != 0 || c.State.StartedAt == "" || c.State.FinishedAt == "" {
		t.Fatalf("exited: %+v", c.State)
	}

	failing := td.create("failing", container.Config{Entrypoint: []string{"exit"}, Cmd: []string{"3"}}, container.HostConfig{})
	td.must("POST", "/containers/failing/start", nil, nil)
	if code := td.wait(failing); code != 3 {
		t.Fatalf("exit code %d", code)
	}
	td.create("other", container.Config{Cmd: []string{"warn", "on stderr"}}, container.HostConfig{})
	td.must("POST", "/containers/other/start", nil, nil)
	td.wait("other")
	if stdout, stderr := td.logs("other"); stdout != "" || stderr != "on stderr\n" {
		t.Fatalf("logs: %q %q", stdout, stderr)
	}

	list := func(query string) []string {
		t.Helper()
		var summaries []container.Summary
		td.must("GET", "/containers/json?"+query, nil, &summaries)
		var names []string
		for _, s := range summaries {
			names = append(names, strings.TrimPrefix(s.Names[0], "/"))
		}
		slices.Sort(names)
		return names
	}
	if names := list(""); len(names) != 0 {
		t.Fatalf("running: %v", names)
	}
	if names := list("all=1"); !slices.Equal(names, []string{"failing", "hello", "other"}) {
		t.Fatalf("all: %v", names)
	}
	if names := list("all=1&filters=" + filterQuery(map[string][]string{"label": {"app=demo"}, "status": {"exited"}})); !slices.Equal(names, []string{"hello"}) {
		t.Fatalf("by label: %v", names)
	}
	if names := list("all=1&filters=" + filterQuery(map[string][]string{"exited": {"3"}})); !slices.Equal(names, []string{"failing"}) {
		t.Fatalf("by exit code: %v", names)
	}
	if names := list("all=1&filters=" + filterQuery(map[string][]string{"name": {"oth"}})); !slices.Equal(names, []string{"other"}) {
		t.Fatalf("by name: %v", names)
	}

	td.must("POST", "/containers/other/rename?name=renamed", nil, nil)
	td.inspect("renamed")
	td.must("DELETE", "/containers/hello", nil, nil)
	td.expect(http.StatusNotFound, "GET", "/containers/hello/json", nil)
	if _, err := os.Stat(filepath.Join(td.d.state, "containers", id)); !os.IsNotExist(err) {
		t.Fatalf("the container's directory remains: %v", err)
	}
	var pruned container.PruneReport
	td.must("POST", "/containers/prune", nil, &pruned)
	if len(pruned.ContainersDeleted) != 2 {
		t.Fatalf("prune: %+v", pruned)
	}

	// The events of the first container, as docker events lists them.
	until := time.Now()
	resp := td.send("GET", fmt.Sprintf("/events?since=%d.%09d&until=%d.%09d&filters=%s", since.Unix(), since.Nanosecond(), until.Unix(), until.Nanosecond(), filterQuery(map[string][]string{"container": {"hello"}})), nil, nil)
	defer resp.Body.Close()
	var actions []string
	for dec := json.NewDecoder(resp.Body); ; {
		var m events.Message
		if err := dec.Decode(&m); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if m.Actor.ID != id || m.Actor.Attributes["name"] != "hello" || m.Actor.Attributes["image"] != fakeImage {
			t.Fatalf("event: %+v", m)
		}
		actions = append(actions, string(m.Action))
	}
	if !slices.Equal(actions, []string{"create", "start", "die", "destroy"}) {
		t.Fatalf("events: %v", actions)
	}
}

func TestDaemonAttachAndExec(t *testing.T) {
	testRegistry(t)
	td := newTestDaemon(t, t.TempDir())
	td.pullImage()

	// docker run -i: attach, start, send the input, and read the output.
	id := td.create("cat", container.Config{Cmd: []string{"cat"}, OpenStdin: true, StdinOnce: true, AttachStdin: true, AttachStdout: true, AttachStderr: true}, container.HostConfig{})
	conn, r := td.hijack("/containers/"+id+"/attach?stream=1&stdin=1&stdout=1&stderr=1", nil)
	td.must("POST", "/containers/"+id+"/start", nil, nil)
	io.WriteString(conn, "piped input")
	conn.CloseWrite()
	if stdout, stderr := demux(t, r); stdout != "piped input" || stderr != "" {
		t.Fatalf("attach: %q %q", stdout, stderr)
	}
	if code := td.wait(id); code != 0 {
		t.Fatalf("exit code %d", code)
	}

	td.create("server", container.Config{}, container.HostConfig{})
	td.must("POST", "/containers/server/start", nil, nil)
	exec := func(req container.ExecCreateRequest, input string) (string, string, container.ExecInspectResponse) {
		t.Helper()
		var created container.ExecCreateResponse
		td.must("POST", "/containers/server/exec", req, &created)
		conn, r := td.hijack("/exec/"+created.ID+"/start", container.ExecStartRequest{})
		if input != "" {
			io.WriteString(conn, input)
		}
		conn.CloseWrite()
		stdout, stderr := demux(t, r)
		var inspect container.ExecInspectResponse
		td.must("GET", "/exec/"+created.ID+"/json", nil, &inspect)
		return stdout, stderr, inspect
	}
	stdout, stderr, inspect := exec(container.ExecCreateRequest{Cmd: []string{"echo", "from", "exec"}, AttachStdout: true, AttachStderr: true}, "")
	if stdout != "from exec\n" || stderr != "" || exitCode(inspect) != 0 || inspect.Running || inspect.ContainerID == "" {
		t.Fatalf("exec: %q %q %+v", stdout, stderr, inspect)
	}
	stdout, _, _ = exec(container.ExecCreateRequest{Cmd: []string{"cat"}, AttachStdin: true, AttachStdout: true}, "exec input")
	if stdout != "exec input" {
		t.Fatalf("exec with input: %q", stdout)
	}
	_, stderr, inspect = exec(container.ExecCreateRequest{Cmd: []string{"missing"}, AttachStdout: true, AttachStderr: true}, "")
	if stderr != "missing: not found\n" || exitCode(inspect) != 127 {
		t.Fatalf("exec of a missing command: %q %+v", stderr, inspect)
	}
	stdout, _, _ = exec(container.ExecCreateRequest{Cmd: []string{"env"}, Env: []string{"EXTRA=1", "FROM_IMAGE=3"}, User: "nobody", WorkingDir: "/tmp", AttachStdout: true}, "")
	if env := strings.Fields(stdout); !slices.Contains(env, "EXTRA=1") || !slices.Contains(env, "FROM_IMAGE=3") || slices.Contains(env, "FROM_IMAGE=1") || !slices.Contains(env, "PATH=/bin") {
		t.Fatalf("exec environment: %q", stdout)
	}

	// An exec of a user that is not, and one that runs detached.
	var created container.ExecCreateResponse
	td.must("POST", "/containers/server/exec", container.ExecCreateRequest{Cmd: []string{"env"}, User: "nobody-else"}, &created)
	td.expect(http.StatusBadRequest, "POST", "/exec/"+created.ID+"/start", container.ExecStartRequest{Detach: true})
	td.must("POST", "/containers/server/exec", container.ExecCreateRequest{Cmd: []string{"exit", "5"}}, &created)
	td.must("POST", "/exec/"+created.ID+"/start", container.ExecStartRequest{Detach: true}, nil)
	eventually(t, "the detached exec", func() bool {
		var inspect container.ExecInspectResponse
		td.must("GET", "/exec/"+created.ID+"/json", nil, &inspect)
		return !inspect.Running && exitCode(inspect) == 5
	})

	td.must("POST", "/containers/server/stop?t=5", nil, nil)
	if stdout, _ := td.logs("server"); stdout != "signal SIGTERM\n" {
		t.Fatalf("logs of the server: %q", stdout)
	}
	td.expect(http.StatusConflict, "POST", "/containers/server/exec", container.ExecCreateRequest{Cmd: []string{"env"}})
}

func TestDaemonStopKillRestart(t *testing.T) {
	testRegistry(t)
	td := newTestDaemon(t, t.TempDir())
	td.pullImage()

	// A process that ignores its stop signal is killed after the grace.
	td.create("stubborn", container.Config{Cmd: []string{"serve", "stubborn"}, StopSignal: "SIGQUIT"}, container.HostConfig{})
	td.must("POST", "/containers/stubborn/start", nil, nil)
	td.expect(http.StatusNotModified, "POST", "/containers/stubborn/start", nil)
	if c := td.inspect("stubborn"); !c.State.Running || c.State.Status != container.StateRunning {
		t.Fatalf("running: %+v", c.State)
	}
	td.must("POST", "/containers/stubborn/stop?t=0", nil, nil)
	if c := td.inspect("stubborn"); c.State.Running || c.State.ExitCode != 137 {
		t.Fatalf("stopped: %+v", c.State)
	}
	if stdout, _ := td.logs("stubborn"); stdout != "signal SIGQUIT\nsignal SIGKILL\n" {
		t.Fatalf("signals: %q", stdout)
	}
	td.expect(http.StatusNotModified, "POST", "/containers/stubborn/stop", nil)
	td.expect(http.StatusConflict, "POST", "/containers/stubborn/kill", nil)

	td.create("server", container.Config{}, container.HostConfig{})
	td.must("POST", "/containers/server/start", nil, nil)
	td.must("POST", "/containers/server/kill?signal=HUP", nil, nil)
	eventually(t, "SIGHUP", func() bool { stdout, _ := td.logs("server"); return stdout == "signal SIGHUP\n" })
	if !td.inspect("server").State.Running {
		t.Fatal("SIGHUP stopped the server")
	}
	runs := td.guests.count()
	td.must("POST", "/containers/server/restart?t=1", nil, nil)
	if c := td.inspect("server"); !c.State.Running || td.guests.count() != runs+1 {
		t.Fatalf("restarted: %+v, %d runs", c.State, td.guests.count()-runs)
	}
	td.expect(http.StatusConflict, "DELETE", "/containers/server", nil)
	td.must("POST", "/containers/server/kill", nil, nil)
	if code := td.wait("server"); code != 137 {
		t.Fatalf("killed: %d", code)
	}
	td.must("POST", "/containers/server/start", nil, nil)
	td.must("DELETE", "/containers/server?force=1", nil, nil)
	td.expect(http.StatusNotFound, "GET", "/containers/server/json", nil)

	// A restart policy restarts a process that failed, as often as it
	// says.
	id := td.create("retry", container.Config{Cmd: []string{"exit", "1"}}, container.HostConfig{RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyOnFailure, MaximumRetryCount: 2}})
	runs = td.guests.count()
	td.must("POST", "/containers/retry/start", nil, nil)
	waiting := td.send("POST", "/containers/"+id+"/wait?condition=removed", nil, nil)
	eventually(t, "the retries", func() bool {
		c := td.inspect(id)
		return c.RestartCount == 2 && !c.State.Running && !c.State.Restarting
	})
	if c := td.inspect(id); c.State.ExitCode != 1 || td.guests.count() != runs+3 {
		t.Fatalf("retries: %+v, %d runs", c.State, td.guests.count()-runs)
	}
	td.must("DELETE", "/containers/retry", nil, nil)
	var exit container.WaitResponse
	if err := json.NewDecoder(waiting.Body).Decode(&exit); err != nil || exit.StatusCode != 1 {
		t.Fatalf("wait for the removal: %+v %v", exit, err)
	}
	waiting.Body.Close()
}

func TestDaemonTerminal(t *testing.T) {
	testRegistry(t)
	td := newTestDaemon(t, t.TempDir())
	td.pullImage()
	id := td.create("tty", container.Config{Cmd: []string{"size"}, Tty: true, OpenStdin: true, AttachStdout: true}, container.HostConfig{ConsoleSize: [2]uint{24, 80}})
	_, r := td.hijack("/containers/"+id+"/attach?stream=1&stdout=1", nil)
	td.must("POST", "/containers/tty/start", nil, nil)
	// A terminal's output is raw, not multiplexed.
	line := func() string {
		t.Helper()
		s, err := r.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := line(); got != "24x80\n" {
		t.Fatalf("first size: %q", got)
	}
	td.must("POST", "/containers/tty/resize?h=30&w=100", nil, nil)
	if got := line(); got != "30x100\n" {
		t.Fatalf("resized: %q", got)
	}
	td.expect(http.StatusBadRequest, "POST", "/containers/tty/resize?h=x&w=100", nil)
	td.must("POST", "/containers/tty/kill", nil, nil)
	if rest, err := io.ReadAll(r); err != nil || string(rest) != "signal SIGKILL\n" {
		t.Fatalf("end of the stream: %q %v", rest, err)
	}
}

func TestDaemonHealthCheck(t *testing.T) {
	testRegistry(t)
	td := newTestDaemon(t, t.TempDir())
	td.pullImage()
	since := time.Now()
	td.create("healthy", container.Config{Healthcheck: &container.HealthConfig{Test: []string{"CMD", "exit", "0"}, Interval: 20 * time.Millisecond}}, container.HostConfig{})
	td.create("unhealthy", container.Config{Healthcheck: &container.HealthConfig{Test: []string{"CMD", "exit", "1"}, Interval: 20 * time.Millisecond, Retries: 2}}, container.HostConfig{})
	td.create("unchecked", container.Config{Healthcheck: &container.HealthConfig{Test: []string{"NONE"}}}, container.HostConfig{})
	for _, name := range []string{"healthy", "unhealthy", "unchecked"} {
		td.must("POST", "/containers/"+name+"/start", nil, nil)
	}
	status := func(name string) container.HealthStatus {
		if h := td.inspect(name).State.Health; h != nil {
			return h.Status
		}
		return ""
	}
	eventually(t, "health", func() bool {
		return status("healthy") == container.Healthy && status("unhealthy") == container.Unhealthy
	})
	if status("unchecked") != "" {
		t.Fatalf("health without a check: %q", status("unchecked"))
	}
	h := td.inspect("unhealthy").State.Health
	if h.FailingStreak < 2 || len(h.Log) < 2 || h.Log[0].ExitCode != 1 {
		t.Fatalf("unhealthy: %+v", h)
	}
	var summaries []container.Summary
	td.must("GET", "/containers/json?filters="+filterQuery(map[string][]string{"health": {"healthy"}}), nil, &summaries)
	if len(summaries) != 1 || summaries[0].Names[0] != "/healthy" || !strings.HasSuffix(summaries[0].Status, "(healthy)") {
		t.Fatalf("healthy containers: %+v", summaries)
	}
	until := time.Now()
	resp := td.send("GET", fmt.Sprintf("/events?since=%d&until=%d.%09d&filters=%s", since.Unix(), until.Unix(), until.Nanosecond(), filterQuery(map[string][]string{"event": {"health_status"}})), nil, nil)
	defer resp.Body.Close()
	var statuses []string
	for dec := json.NewDecoder(resp.Body); ; {
		var m events.Message
		if err := dec.Decode(&m); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		statuses = append(statuses, m.Actor.Attributes["name"]+" "+string(m.Action))
	}
	slices.Sort(statuses)
	if !slices.Equal(statuses, []string{"healthy health_status: healthy", "unhealthy health_status: unhealthy"}) {
		t.Fatalf("health events: %q", statuses)
	}
}

func TestDaemonNetworks(t *testing.T) {
	testRegistry(t)
	td := newTestDaemon(t, t.TempDir())
	td.pullImage()
	var created network.CreateResponse
	td.must("POST", "/networks/create", network.CreateRequest{Name: "app", Labels: map[string]string{"project": "demo"}}, &created)
	td.expect(http.StatusConflict, "POST", "/networks/create", network.CreateRequest{Name: "app"})
	var list []network.Summary
	td.must("GET", "/networks", nil, &list)
	var names []string
	for _, n := range list {
		names = append(names, n.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"app", "bridge", "host", "none"}) {
		t.Fatalf("networks: %v", names)
	}
	td.must("GET", "/networks?filters="+filterQuery(map[string][]string{"label": {"project=demo"}}), nil, &list)
	if len(list) != 1 || list[0].ID != created.ID {
		t.Fatalf("networks by label: %+v", list)
	}

	cfg := container.Config{Hostname: "db-host"}
	req := container.CreateRequest{Config: &cfg, HostConfig: &container.HostConfig{NetworkMode: "app"}, NetworkingConfig: &network.NetworkingConfig{
		EndpointsConfig: map[string]*network.EndpointSettings{"app": {Aliases: []string{"database"}}},
	}}
	cfg.Image = fakeImage
	var resp container.CreateResponse
	td.must("POST", "/containers/create?name=db", req, &resp)
	td.must("POST", "/containers/db/start", nil, nil)
	o := td.guests.last()
	if o.network == nil || o.offline || len(o.hosts) == 0 {
		t.Fatalf("run options: %+v", o)
	}
	if names := strings.Fields(o.hosts[0])[1:]; !slices.Equal(names, []string{"db", resp.ID[:12], "database", "db-host"}) {
		t.Fatalf("names on the network: %q", o.hosts[0])
	}
	var inspect network.Inspect
	td.must("GET", "/networks/app", nil, &inspect)
	if inspect.ID != created.ID || inspect.Labels["project"] != "demo" || len(inspect.Containers) != 1 {
		t.Fatalf("network: %+v", inspect)
	}
	c := td.inspect("db")
	if ep := c.NetworkSettings.Networks["app"]; ep == nil || !slices.Contains(ep.Aliases, "database") || !ep.IPAddress.IsValid() {
		t.Fatalf("endpoint: %+v", c.NetworkSettings.Networks)
	}
	td.expect(http.StatusForbidden, "DELETE", "/networks/app", nil)
	td.expect(http.StatusForbidden, "DELETE", "/networks/bridge", nil)
	td.expect(http.StatusForbidden, "POST", "/networks/bridge/connect", network.ConnectRequest{Container: "db"})

	// A container that does not run joins and leaves networks.
	td.must("POST", "/containers/db/stop", nil, nil)
	td.must("POST", "/networks/bridge/connect", network.ConnectRequest{Container: "db"}, nil)
	if networks := td.inspect("db").NetworkSettings.Networks; len(networks) != 2 || networks["bridge"] == nil {
		t.Fatalf("connected: %+v", networks)
	}
	td.must("POST", "/networks/bridge/disconnect", network.DisconnectRequest{Container: "db"}, nil)
	td.must("DELETE", "/containers/db", nil, nil)
	td.must("DELETE", "/networks/app", nil, nil)
	td.expect(http.StatusNotFound, "GET", "/networks/app", nil)

	created = network.CreateResponse{}
	td.must("POST", "/networks/create", network.CreateRequest{Name: "inside", Internal: true}, &created)
	if created.Warning != "" {
		t.Fatalf("internal network warning: %s", created.Warning)
	}
	td.must("GET", "/networks/inside", nil, &inspect)
	if !inspect.Internal || inspect.ID != created.ID {
		t.Fatalf("internal network: %+v", inspect)
	}
	td.create("local", container.Config{Cmd: []string{"echo"}}, container.HostConfig{NetworkMode: "inside"})
	td.must("POST", "/containers/local/start", nil, nil)
	if o := td.guests.last(); o.network == nil || o.loopback || o.offline || o.policy != roomette.NetworkIsolated {
		t.Fatalf("internal network: %+v", o)
	}

	// The host's network, and the default one.
	td.create("host", container.Config{Cmd: []string{"echo"}}, container.HostConfig{NetworkMode: "host"})
	td.must("POST", "/containers/host/start", nil, nil)
	if o := td.guests.last(); !o.loopback || o.network != nil {
		t.Fatalf("host network: %+v", o)
	}
	td.create("default", container.Config{Cmd: []string{"echo"}}, container.HostConfig{NetworkMode: "default"})
	td.must("POST", "/containers/default/start", nil, nil)
	if o := td.guests.last(); o.loopback || o.network == nil {
		t.Fatalf("default network: %+v", o)
	}
	td.expect(http.StatusBadRequest, "POST", "/containers/create", container.CreateRequest{Config: &container.Config{Image: fakeImage}, HostConfig: &container.HostConfig{NetworkMode: "container:host"}})
}

func TestDaemonVolumes(t *testing.T) {
	testRegistry(t)
	td := newTestDaemon(t, t.TempDir())
	td.pullImage()
	var v dockervolume.Volume
	td.must("POST", "/volumes/create", dockervolume.CreateRequest{Name: "data", Labels: map[string]string{"keep": "yes"}}, &v)
	if v.Name != "data" || v.Driver != "local" || v.Mountpoint != filepath.Join(td.d.volumesDir(), "data") {
		t.Fatalf("volume: %+v", v)
	}
	td.expect(http.StatusBadRequest, "POST", "/volumes/create", dockervolume.CreateRequest{Name: "x", Driver: "nfs"})
	var list dockervolume.ListResponse
	td.must("GET", "/volumes?filters="+filterQuery(map[string][]string{"label": {"keep"}}), nil, &list)
	if len(list.Volumes) != 1 || list.Volumes[0].Labels["keep"] != "yes" {
		t.Fatalf("volumes: %+v", list)
	}
	bind := t.TempDir()
	td.create("user", container.Config{Cmd: []string{"echo"}}, container.HostConfig{
		Binds:  []string{"data:/data:ro", bind + ":/bind"},
		Mounts: []mount.Mount{{Type: mount.TypeTmpfs, Target: "/scratch"}},
	})
	td.expect(http.StatusBadRequest, "POST", "/containers/create", container.CreateRequest{Config: &container.Config{Image: fakeImage}, HostConfig: &container.HostConfig{Binds: []string{"data:/same", "data:/same"}}})
	td.must("POST", "/containers/user/start", nil, nil)
	td.wait("user")
	o := td.guests.last()
	if len(o.volumes) != 2 || o.volumes[0] != (volume{source: "data", target: "/data", named: true, readonly: true}) ||
		o.volumes[1].source != bind || o.volumes[1].target != "/bind" || len(o.tmpfs) != 1 || o.tmpfs[0].target != "/scratch" {
		t.Fatalf("mounts: %+v %+v", o.volumes, o.tmpfs)
	}
	if mounts := td.inspect("user").Mounts; len(mounts) != 3 {
		t.Fatalf("inspected mounts: %+v", mounts)
	}
	td.expect(http.StatusConflict, "DELETE", "/volumes/data", nil)
	td.must("DELETE", "/containers/user", nil, nil)
	td.must("DELETE", "/volumes/data", nil, nil)
	td.expect(http.StatusNotFound, "GET", "/volumes/data", nil)
}

func TestDaemonImages(t *testing.T) {
	testRegistry(t)
	td := newTestDaemon(t, t.TempDir())
	td.pullImage()
	td.must("POST", "/images/"+fakeImage+"/tag?repo=fake&tag=latest", nil, nil)
	var images []image.Summary
	td.must("GET", "/images/json", nil, &images)
	if len(images) != 1 || !slices.Equal(images[0].RepoTags, []string{"fake:latest", fakeImage}) {
		t.Fatalf("images: %+v", images)
	}
	var inspect image.InspectResponse
	td.must("GET", "/images/fake/json", nil, &inspect)
	if inspect.ID != images[0].ID || inspect.Architecture != hostPlatform().Architecture || !slices.Equal(inspect.Config.Cmd, []string{"serve"}) {
		t.Fatalf("image: %+v", inspect)
	}
	td.expect(http.StatusNotFound, "GET", "/images/missing/json", nil)

	// docker save and docker load.
	resp := td.send("GET", "/images/get?names=fake", nil, nil)
	archive, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || len(archive) == 0 {
		t.Fatalf("save: %d %v", resp.StatusCode, err)
	}

	// An image that a container uses keeps its last name.
	td.create("user", container.Config{Image: "fake"}, container.HostConfig{})
	var deleted []image.DeleteResponse
	td.must("DELETE", "/images/fake", nil, &deleted)
	if len(deleted) != 1 || deleted[0].Untagged != "fake:latest" {
		t.Fatalf("untagged: %+v", deleted)
	}
	td.expect(http.StatusConflict, "DELETE", "/images/"+fakeImage, nil)
	td.must("DELETE", "/containers/user", nil, nil)
	td.must("DELETE", "/images/"+fakeImage, nil, &deleted)
	td.must("GET", "/images/json", nil, &images)
	if len(images) != 0 {
		t.Fatalf("images after delete: %+v", images)
	}

	resp = td.send("POST", "/images/load?quiet=1", bytes.NewReader(archive), http.Header{"Content-Type": {"application/x-tar"}})
	loaded, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Contains(loaded, []byte("fake:latest")) {
		t.Fatalf("load: %d %s", resp.StatusCode, loaded)
	}
	td.must("GET", "/images/json", nil, &images)
	if len(images) != 1 || images[0].ID != inspect.ID {
		t.Fatalf("loaded: %+v", images)
	}
}

// A container outlives its daemon, and runs again with the next one where
// its restart policy says so.
func TestDaemonRestore(t *testing.T) {
	testRegistry(t)
	state := t.TempDir()
	first := newTestDaemon(t, state)
	first.pullImage()
	first.create("kept", container.Config{Cmd: []string{"echo", "kept"}}, container.HostConfig{})
	first.must("POST", "/containers/kept/start", nil, nil)
	first.wait("kept")
	first.create("always", container.Config{}, container.HostConfig{RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyAlways}})
	first.must("POST", "/containers/always/start", nil, nil)
	first.create("stopped", container.Config{}, container.HostConfig{RestartPolicy: container.RestartPolicy{Name: container.RestartPolicyUnlessStopped}})
	first.must("POST", "/containers/stopped/start", nil, nil)
	first.must("POST", "/containers/stopped/stop", nil, nil)
	first.close()

	second := newTestDaemon(t, state)
	second.d.restartContainers()
	if c := second.inspect("kept"); c.State.Status != container.StateExited || c.State.ExitCode != 0 {
		t.Fatalf("restored: %+v", c.State)
	}
	if stdout, _ := second.logs("kept"); stdout != "kept\n" {
		t.Fatalf("restored logs: %q", stdout)
	}
	eventually(t, "the restart", func() bool { return second.inspect("always").State.Running })
	if second.inspect("stopped").State.Running {
		t.Fatal("a container that was stopped runs again")
	}
}

func TestRewriteSolve(t *testing.T) {
	exporter := func(typ string, attrs map[string]string) []byte {
		var m []byte
		m = protoAppendBytes(m, 1, []byte(typ))
		return protoAppendMap(m, 2, attrs)
	}
	type result struct {
		exporters []buildExporter
		session   string
		export    int
		push      []string
		other     []int
	}
	rewrite := func(msg []byte) result {
		t.Helper()
		out, session, export, push, err := rewriteSolve(msg)
		if err != nil {
			t.Fatal(err)
		}
		fields, err := protoFields(out)
		if err != nil {
			t.Fatal(err)
		}
		r := result{session: session, export: export, push: push}
		for _, f := range fields {
			if f.num != 13 {
				r.other = append(r.other, f.num)
				continue
			}
			sub, _ := protoFields(f.data)
			e := buildExporter{attrs: map[string]string{}}
			for _, s := range sub {
				switch s.num {
				case 1:
					e.typ = string(s.data)
				case 2:
					k, v, _ := protoMapEntry(s.data)
					e.attrs[k] = v
				}
			}
			r.exporters = append(r.exporters, e)
		}
		return r
	}
	same := func(got []buildExporter, want ...buildExporter) bool {
		return slices.EqualFunc(got, want, func(a, b buildExporter) bool {
			return a.typ == b.typ && fmt.Sprint(a.attrs) == fmt.Sprint(b.attrs)
		})
	}

	// docker build -t, with a local output besides.
	var msg []byte
	msg = protoAppendBytes(msg, 1, []byte("ref"))
	msg = protoAppendBytes(msg, 5, []byte("session-id"))
	msg = protoAppendBytes(msg, 13, exporter("moby", map[string]string{"name": "app:v1"}))
	msg = protoAppendBytes(msg, 13, exporter("local", map[string]string{"dest": "out"}))
	r := rewrite(msg)
	if r.session != "session-id" || r.export != 1 || !slices.Equal(r.other, []int{1, 5}) ||
		!same(r.exporters, buildExporter{"local", map[string]string{"dest": "out"}}, buildExporter{"oci", map[string]string{"name": "app:v1", "tar": "true"}}) {
		t.Fatalf("moby: %+v", r)
	}
	// docker build --push: the image comes to the store, and the daemon
	// pushes it from there.
	msg = protoAppendBytes(nil, 13, exporter("image", map[string]string{"name": "registry.example.test/app,registry.example.test/app:v2", "push": "true"}))
	r = rewrite(msg)
	if r.export != 0 || !slices.Equal(r.push, []string{"registry.example.test/app", "registry.example.test/app:v2"}) ||
		!same(r.exporters, buildExporter{"oci", map[string]string{"name": "registry.example.test/app,registry.example.test/app:v2", "tar": "true"}}) {
		t.Fatalf("push: %+v", r)
	}
	// An older client's exporter, in the fields that came before.
	msg = protoAppendBytes(nil, 3, []byte("moby"))
	var entry []byte
	entry = protoAppendBytes(entry, 1, []byte("name"))
	entry = protoAppendBytes(entry, 2, []byte("old:v1"))
	msg = protoAppendBytes(msg, 4, entry)
	r = rewrite(msg)
	if r.export != 0 || len(r.other) != 0 || !same(r.exporters, buildExporter{"oci", map[string]string{"name": "old:v1", "tar": "true"}}) {
		t.Fatalf("deprecated exporter: %+v", r)
	}
	// A build without an image for the store.
	r = rewrite(protoAppendBytes(nil, 13, exporter("cacheonly", nil)))
	if r.export != -1 || !same(r.exporters, buildExporter{"cacheonly", map[string]string{}}) {
		t.Fatalf("no image: %+v", r)
	}
	if _, _, _, _, err := rewriteSolve([]byte{0x0a, 0x05, 'a'}); err == nil {
		t.Fatal("a truncated message was read")
	}
}

// testGuestDaemon runs containers of tag, an image of guest-probe.go, with
// the daemon in guests of Roomette: docker run -i, a health check, docker
// exec with and without a terminal, a published port and docker stop.
func testGuestDaemon(t *testing.T, tag string) {
	td := newTestDaemon(t, os.Getenv("TIMMY_HOME"))
	td.d.run = td.d.runGuest
	repository, version, _ := strings.Cut(tag, ":")
	resp := td.send("POST", "/images/create?fromImage="+repository+"&tag="+version, nil, nil)
	pulled, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if bytes.Contains(pulled, []byte(`"error"`)) {
		t.Fatalf("pull: %s", pulled)
	}

	for _, tc := range []struct {
		host container.HostConfig
		want string
	}{
		{container.HostConfig{}, "denied\n"},
		{container.HostConfig{CapAdd: []string{"SYS_ADMIN"}}, "mounted\n"},
		{container.HostConfig{Privileged: true}, "mounted\n"},
	} {
		id := td.create("", container.Config{Image: tag, Cmd: []string{"/probe", "mount"}}, tc.host)
		td.must("POST", "/containers/"+id+"/start", nil, nil)
		code := td.wait(id)
		if stdout, stderr := td.logs(id); code != 0 || stdout != tc.want {
			t.Fatalf("mount: exit %d, %q %q, want %q", code, stdout, stderr, tc.want)
		}
		td.must("DELETE", "/containers/"+id, nil, nil)
	}

	// Query this very daemon from a non-root user with no network. Both
	// styles of bind work, also at a second path and with a read-only bind.
	socket := td.create("socket-test", container.Config{
		Image: tag, User: "123:456", Cmd: []string{"/probe", "socket", "/var/run/docker.sock", "/api"},
	}, container.HostConfig{
		Binds:  []string{"/var/run/docker.sock:/var/run/docker.sock:ro"},
		Mounts: []mount.Mount{{Type: mount.TypeBind, Source: "//var/run/docker.sock", Target: "/api"}},
	})
	td.must("POST", "/containers/"+socket+"/start", nil, nil)
	socketCode := td.wait(socket)
	if stdout, stderr := td.logs(socket); socketCode != 0 || stdout != "/var/run/docker.sock\n/api\n" {
		t.Fatalf("Docker socket: exit %d, %q %q", socketCode, stdout, stderr)
	}
	td.must("DELETE", "/containers/"+socket, nil, nil)

	id := td.create("", container.Config{Image: tag, Cmd: []string{"/probe", "echo-input"}, OpenStdin: true, StdinOnce: true, AttachStdin: true, AttachStdout: true, AttachStderr: true}, container.HostConfig{})
	defer func() { td.call("DELETE", "/containers/"+id+"?force=1", nil, nil) }()
	conn, r := td.hijack("/containers/"+id+"/attach?stream=1&stdin=1&stdout=1&stderr=1", nil)
	td.must("POST", "/containers/"+id+"/start", nil, nil)
	io.WriteString(conn, "guest input")
	conn.CloseWrite()
	if stdout, stderr := demux(t, r); stdout != "guest input" || stderr != "separate stderr" {
		t.Fatalf("attach: %q %q", stdout, stderr)
	}
	if code := td.wait(id); code != 0 {
		t.Fatalf("exit code %d", code)
	}
	if stdout, stderr := td.logs(id); stdout != "guest input" || stderr != "separate stderr" {
		t.Fatalf("logs: %q %q", stdout, stderr)
	}

	// On an internal network a real guest cannot use the host alias.
	td.must("POST", "/networks/create", network.CreateRequest{Name: "inside", Internal: true}, nil)
	local, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer local.Close()
	_, port, _ := net.SplitHostPort(local.Addr().String())
	alias := net.JoinHostPort(roomette.HostIP, port)
	blocked := td.create("", container.Config{Image: tag, Cmd: []string{"/probe", "refused", alias}}, container.HostConfig{NetworkMode: "inside"})
	td.must("POST", "/containers/"+blocked+"/start", nil, nil)
	code := td.wait(blocked)
	if stdout, stderr := td.logs(blocked); code != 0 || stdout != "refused at "+alias+"\n" {
		t.Fatalf("internal network: exit %d, %q %q", code, stdout, stderr)
	}
	td.must("DELETE", "/containers/"+blocked, nil, nil)
	td.must("DELETE", "/networks/inside", nil, nil)

	server := td.create("", container.Config{
		Image: tag, Cmd: []string{"/probe", "serve"}, ExposedPorts: network.PortSet{network.MustParsePort("8042/tcp"): {}},
		Healthcheck: &container.HealthConfig{Test: []string{"CMD", "/probe", "child"}, Interval: 200 * time.Millisecond},
	}, container.HostConfig{NetworkMode: "bridge", PortBindings: network.PortMap{network.MustParsePort("8042/tcp"): {{HostIP: netip.MustParseAddr("127.0.0.1")}}}})
	defer func() { td.call("DELETE", "/containers/"+server+"?force=1", nil, nil) }()
	td.must("POST", "/containers/"+server+"/start", nil, nil)
	eventually(t, "a healthy server", func() bool {
		h := td.inspect(server).State.Health
		return h != nil && h.Status == container.Healthy
	})
	eventually(t, "the server to listen", func() bool { stdout, _ := td.logs(server); return stdout == "listening\n" })
	bindings := td.inspect(server).NetworkSettings.Ports[network.MustParsePort("8042/tcp")]
	if len(bindings) != 1 || bindings[0].HostPort == "" {
		t.Fatalf("published: %+v", bindings)
	}
	call, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", bindings[0].HostPort), 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	call.SetDeadline(time.Now().Add(10 * time.Second))
	var reply [4]byte
	if _, err = io.WriteString(call, "ping"); err == nil {
		_, err = io.ReadFull(call, reply[:])
	}
	call.Close()
	if err != nil || string(reply[:]) != "pong" {
		t.Fatalf("published port: %q %v", reply, err)
	}

	exec := func(req container.ExecCreateRequest, input string) (*bufio.Reader, string) {
		t.Helper()
		var created container.ExecCreateResponse
		td.must("POST", "/containers/"+server+"/exec", req, &created)
		conn, r := td.hijack("/exec/"+created.ID+"/start", container.ExecStartRequest{Tty: req.Tty})
		io.WriteString(conn, input)
		conn.CloseWrite()
		return r, created.ID
	}
	r, execID := exec(container.ExecCreateRequest{Cmd: []string{"/probe", "echo-input"}, AttachStdin: true, AttachStdout: true, AttachStderr: true}, "exec input")
	if stdout, stderr := demux(t, r); stdout != "exec input" || stderr != "separate stderr" {
		t.Fatalf("exec: %q %q", stdout, stderr)
	}
	var inspect container.ExecInspectResponse
	td.must("GET", "/exec/"+execID+"/json", nil, &inspect)
	if exitCode(inspect) != 0 {
		t.Fatalf("exec: %+v", inspect)
	}
	// A line of input reaches the process at once, and its answer the
	// client.
	var created container.ExecCreateResponse
	td.must("POST", "/containers/"+server+"/exec", container.ExecCreateRequest{Cmd: []string{"/probe", "echo-lines"}, AttachStdin: true, AttachStdout: true}, &created)
	conn, r = td.hijack("/exec/"+created.ID+"/start", container.ExecStartRequest{})
	conn.SetReadDeadline(time.Now().Add(30 * time.Second))
	for _, line := range []string{"first\n", "second\n"} {
		io.WriteString(conn, line)
		var header [8]byte
		if _, err := io.ReadFull(r, header[:]); err != nil {
			t.Fatalf("the answer to %q: %v", line, err)
		}
		answer := make([]byte, binary.BigEndian.Uint32(header[4:]))
		if _, err := io.ReadFull(r, answer); err != nil || string(answer) != line {
			t.Fatalf("the answer to %q: %q %v", line, answer, err)
		}
	}
	conn.CloseWrite()
	r, _ = exec(container.ExecCreateRequest{Cmd: []string{"/probe", "tty"}, Tty: true, AttachStdout: true, AttachStderr: true}, "")
	if output, err := io.ReadAll(r); err != nil || string(output) != "tty stdout and stderr" {
		t.Fatalf("exec with a terminal: %q %v", output, err)
	}

	td.must("POST", "/containers/"+server+"/stop?t=2", nil, nil)
	if c := td.inspect(server); c.State.Running || c.State.Health.Status != container.Unhealthy {
		t.Fatalf("stopped: %+v %+v", c.State, c.State.Health)
	}

	testGuestVolumeArchive(t, td, tag)

	// docker cp works with the files of a container that does not run, and
	// they stay from one run to the next, and from one daemon to the next.
	kept := td.create("", container.Config{Image: tag, Cmd: []string{"/probe", "keep"}}, container.HostConfig{})
	defer func() { td.call("DELETE", "/containers/"+kept+"?force=1", nil, nil) }()
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	tw.WriteHeader(&tar.Header{Name: "copied/", Typeflag: tar.TypeDir, Mode: 0755})
	tw.WriteHeader(&tar.Header{Name: "copied/hello", Typeflag: tar.TypeReg, Mode: 0644, Size: 6})
	io.WriteString(tw, "hello\n")
	tw.Close()
	resp = td.send("PUT", "/containers/"+kept+"/archive?path=/", &archive, http.Header{"Content-Type": {"application/x-tar"}})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("copy into a container that does not run: %s", resp.Status)
	}
	stat := func(path string) pathStat {
		t.Helper()
		resp := td.send("HEAD", "/containers/"+kept+"/archive?path="+path, nil, nil)
		resp.Body.Close()
		data, err := base64.StdEncoding.DecodeString(resp.Header.Get("X-Docker-Container-Path-Stat"))
		var s pathStat
		if err == nil {
			err = json.Unmarshal(data, &s)
		}
		if resp.StatusCode != http.StatusOK || err != nil {
			t.Fatalf("stat %s: %s %v", path, resp.Status, err)
		}
		return s
	}
	if s := stat("/copied/hello"); s.Size != 6 || s.Mode != 0644 {
		t.Fatalf("stat of a copy: %+v", s)
	}
	run := func(want string) {
		t.Helper()
		td.must("POST", "/containers/"+kept+"/start", nil, nil)
		if code := td.wait(kept); code != 0 {
			t.Fatalf("exit code %d", code)
		}
		if stdout, _ := td.logs(kept); !strings.HasSuffix(stdout, want) {
			t.Fatalf("logs: %q, want %q at the end", stdout, want)
		}
	}
	run("hello\nrun\n")
	resp = td.send("GET", "/containers/"+kept+"/archive?path=/kept", nil, nil)
	copied := tar.NewReader(resp.Body)
	h, err := copied.Next()
	var data []byte
	if err == nil {
		data, err = io.ReadAll(copied)
	}
	resp.Body.Close()
	if err != nil || h.Name != "kept" || string(data) != "run\n" {
		t.Fatalf("copy from a container that does not run: %v %q %v", h, data, err)
	}
	run("hello\nrun\nrun\n")
	td.close()
	td = newTestDaemon(t, os.Getenv("TIMMY_HOME"))
	td.d.run = td.d.runGuest
	run("hello\nrun\nrun\nrun\n")
}

func testGuestVolumeArchive(t *testing.T, td *testDaemon, tag string) {
	bind := t.TempDir()
	input := filepath.Join(t.TempDir(), "input")
	if err := os.WriteFile(input, []byte("input"), 0644); err != nil {
		t.Fatal(err)
	}
	// List the child first. Both the run and the file access guest must
	// mount its parent before it. The socket needs no relay after exit.
	id := td.create("", container.Config{Image: tag, Cmd: []string{"/probe", "volume"}}, container.HostConfig{
		Binds:  []string{bind + ":/volume/bind", "archive:/volume", "/var/run/docker.sock:/var/run/docker.sock"},
		Mounts: []mount.Mount{{Type: mount.TypeBind, Source: input, Target: "/input", ReadOnly: true}},
	})
	defer func() { td.call("DELETE", "/containers/"+id+"?force=1", nil, nil) }()
	archive := "/containers/" + id + "/archive?path="
	td.must("POST", "/containers/"+id+"/start", nil, nil)
	if code := td.wait(id); code != 0 {
		_, stderr := td.logs(id)
		t.Fatalf("volume: exit %d, %s", code, stderr)
	}
	td.expect(http.StatusOK, "HEAD", archive+"/alias/from-guest", nil)
	for path, want := range map[string]map[string]string{
		"/volume/from-guest": {"from-guest": "named"},
		"/alias/.":           {"./from-guest": "named", "./bind/file": "bind"},
		"/input":             {"input": "input"},
	} {
		resp := td.send("GET", archive+path, nil, nil)
		tr := tar.NewReader(resp.Body)
		got := map[string]string{}
		for {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("copy %s: %v (%s)", path, err, resp.Status)
			}
			if h.Typeflag == tar.TypeReg {
				data, err := io.ReadAll(tr)
				if err != nil {
					t.Fatal(err)
				}
				got[h.Name] = string(data)
			}
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !maps.Equal(got, want) {
			t.Fatalf("copy %s: %s, %v, want %v", path, resp.Status, got, want)
		}
	}
}
