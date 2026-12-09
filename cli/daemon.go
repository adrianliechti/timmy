package cli

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/gofrs/flock"
	"github.com/spf13/pflag"
)

// A daemon serves the Docker Engine API for the containers, images, volumes
// and networks of the state directory, so that Docker's own CLI, Compose and
// the tools that speak the API work with timmy. Each container that runs has
// a guest of its own in the daemon's process, which ends them all when it
// stops.
type daemon struct {
	cmd     Command
	state   string
	version string
	debug   bool
	ctx     context.Context // The daemon's life. Every guest ends with it.
	run     guestRunner     // Runs the guest of a container.

	mu         sync.Mutex
	containers map[string]*daemonContainer // By ID.
	networks   map[string]*daemonNetwork   // By ID.
	execs      map[string]*daemonExec      // By ID.
	events     eventHub
	builder    *buildGuest
	supervised sync.WaitGroup // The runs of the containers.
	stopping   bool           // The daemon stops: no container starts or restarts.
}

const daemonUsage = `Usage: %s daemon [OPTIONS]

Serve the Docker Engine API, so that docker and docker compose use timmy.
Each container runs in a guest of its own in the daemon's process.
Press Ctrl-C to stop the daemon and its containers.

Options:
`

func (cmd Command) daemon(ctx context.Context, args []string) (result error) {
	f := pflag.NewFlagSet("daemon", pflag.ContinueOnError)
	f.SetOutput(cmd.Stdout)
	host := f.StringP("host", "H", "", "Where to listen: unix://PATH, tcp://127.0.0.1:PORT, or on Windows npipe:////./pipe/NAME (default unix://$TIMMY_HOME/docker.sock, on Windows npipe:////./pipe/timmy)")
	debug := f.Bool("debug", false, "Print each request of the API")
	noContext := f.Bool("no-context", false, "Leave the Docker CLI context as it is")
	f.Usage = func() {
		fmt.Fprintf(cmd.Stdout, daemonUsage, cmd.Name)
		f.PrintDefaults()
	}
	if err := f.Parse(args); errors.Is(err, pflag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if f.NArg() > 0 {
		return fmt.Errorf("daemon takes no arguments, got %q", f.Arg(0))
	}
	state, err := stateDir()
	if err != nil {
		return err
	}
	if err = os.MkdirAll(state, 0700); err != nil {
		return err
	}
	lock := flock.New(filepath.Join(state, "daemon.lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !locked {
		return fmt.Errorf("another timmy daemon uses %s", state)
	}
	defer lock.Close()
	if *host == "" {
		*host = defaultDaemonHost(state)
	}
	ln, err := listenDaemon(*host)
	if err != nil {
		return err
	}
	d := newDaemon(ctx, cmd, state)
	d.debug = *debug
	d.run = d.runGuest
	if err := d.load(); err != nil {
		ln.Close()
		return err
	}
	endpoint := *host
	if addr, ok := ln.Addr().(*net.TCPAddr); ok {
		clientAddr := *addr
		if addr.IP.IsUnspecified() {
			clientAddr.IP = net.IPv6loopback
			if addr.IP.To4() != nil {
				clientAddr.IP = net.IPv4(127, 0, 0, 1)
			}
		}
		endpoint = "tcp://" + clientAddr.String()
	} else if path, ok := strings.CutPrefix(endpoint, "unix://"); ok {
		if abs, err := filepath.Abs(path); err == nil {
			endpoint = "unix://" + abs
		}
	}
	fmt.Fprintf(cmd.Stderr, "Docker API at %s\n", endpoint)
	if !*noContext {
		name, restore, err := selectDockerContext(ctx, loginDir(), endpoint)
		if err != nil {
			fmt.Fprintf(cmd.Stderr, "Could not select the Docker context: %v\nUse DOCKER_HOST=%s to connect.\n", err, endpoint)
		} else {
			fmt.Fprintf(cmd.Stderr, "Selected Docker context %s (docker --context %s ps).\n", name, name)
			defer func() {
				if err := restore(); err != nil {
					result = errors.Join(result, fmt.Errorf("restore Docker context: %w", err))
				}
			}()
		}
	}
	fmt.Fprintln(cmd.Stderr, "Press Ctrl-C to stop the daemon and its containers.")
	d.restartContainers()
	server := &http.Server{Handler: d.handler(), ReadHeaderTimeout: time.Minute, BaseContext: func(net.Listener) context.Context { return context.WithoutCancel(ctx) }}
	served := make(chan error, 1)
	go func() { served <- server.Serve(ln) }()
	select {
	case err = <-served:
	case <-ctx.Done():
	}
	fmt.Fprintln(cmd.Stderr, "Stopping the containers")
	d.shutdown()
	server.Close()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	return err
}

func newDaemon(ctx context.Context, cmd Command, state string) *daemon {
	return &daemon{
		cmd: cmd, state: state, version: cmp.Or(cmd.Version, "dev"), ctx: ctx,
		containers: map[string]*daemonContainer{}, networks: map[string]*daemonNetwork{}, execs: map[string]*daemonExec{},
	}
}

// defaultDaemonHost is where the daemon listens unless told otherwise.
func defaultDaemonHost(state string) string {
	if runtime.GOOS == "windows" {
		return "npipe:////./pipe/timmy"
	}
	return "unix://" + filepath.Join(state, "docker.sock")
}

// listenDaemon listens where host says, as DOCKER_HOST names it.
func listenDaemon(host string) (net.Listener, error) {
	scheme, address, ok := strings.Cut(host, "://")
	if !ok {
		return nil, fmt.Errorf("invalid --host %q, expected unix://PATH, tcp://ADDRESS or npipe://PATH", host)
	}
	switch scheme {
	case "unix":
		if address == "" {
			return nil, errors.New("--host unix:// needs a path")
		}
		// A socket that no daemon answers on is left from one that ended.
		if c, err := net.DialTimeout("unix", address, time.Second); err == nil {
			c.Close()
			return nil, fmt.Errorf("a daemon listens at %s already", address)
		}
		os.Remove(address)
		if err := os.MkdirAll(filepath.Dir(address), 0700); err != nil {
			return nil, err
		}
		ln, err := net.Listen("unix", address)
		if err != nil {
			return nil, err
		}
		// Whoever reaches the API runs containers with the user's files.
		if err := os.Chmod(address, 0600); err != nil && runtime.GOOS != "windows" {
			ln.Close()
			return nil, err
		}
		return ln, nil
	case "tcp":
		u, err := url.Parse(host)
		if err != nil || u.Host == "" {
			return nil, fmt.Errorf("invalid --host %q", host)
		}
		return net.Listen("tcp", u.Host)
	case "npipe":
		return listenPipe(address)
	}
	return nil, fmt.Errorf("unsupported --host %q, expected unix://, tcp:// or npipe://", host)
}

// randomID is a new ID of a container, an exec or a network: 64 hexadecimal
// digits, as Docker's are.
func randomID() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// logf prints a line of what the daemon does.
func (d *daemon) logf(format string, args ...any) {
	fmt.Fprintf(d.cmd.Stderr, time.Now().Format("15:04:05")+" "+format+"\n", args...)
}

// load reads the networks and containers that an earlier daemon left. A
// container that ran then has stopped since.
func (d *daemon) load() error {
	if err := d.loadNetworks(); err != nil {
		return err
	}
	return d.loadContainers()
}

// shutdown stops every container, each with its own time to stop, and then
// the builder and the networks.
func (d *daemon) shutdown() {
	d.mu.Lock()
	d.stopping = true
	var running []*daemonContainer
	for _, c := range d.containers {
		running = append(running, c)
	}
	d.mu.Unlock()
	var wg sync.WaitGroup
	for _, c := range running {
		wg.Go(func() { c.stop(context.Background(), -1, true) })
	}
	wg.Wait()
	d.supervised.Wait()
	d.mu.Lock()
	builder := d.builder
	d.mu.Unlock()
	if builder != nil {
		builder.close()
	}
	d.mu.Lock()
	// The containers' logs close with the daemon, which may not end its
	// process: Windows removes no file that is open.
	for _, c := range d.containers {
		c.output.close()
	}
	for _, n := range d.networks {
		n.close()
	}
	d.mu.Unlock()
}

// statusWriter records the status of a response for the debug log.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// handler is the API: the version that a path starts with is taken off, and
// a client older than the oldest version is refused.
func (d *daemon) handler() http.Handler {
	mux := d.routes()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		original := r.URL.Path
		if m := versionPrefix.FindStringSubmatch(r.URL.Path); m != nil {
			if versionLess(m[1], apiMinVersion) {
				writeError(w, badRequest("client version %s is too old. Minimum supported API version is %s, please upgrade your client to a newer version", m[1], apiMinVersion))
				return
			}
			r.URL.Path = "/" + strings.TrimPrefix(r.URL.Path[len(m[0]):], "/")
		}
		sw := &statusWriter{ResponseWriter: w}
		mux.ServeHTTP(sw, r)
		if d.debug {
			status := "hijacked"
			if sw.status != 0 {
				status = fmt.Sprint(sw.status)
			}
			d.logf("%s %s %s (%s)", r.Method, original+queryString(r), status, time.Since(started).Round(time.Millisecond))
		}
	})
}

func queryString(r *http.Request) string {
	if r.URL.RawQuery == "" {
		return ""
	}
	return "?" + r.URL.RawQuery
}

// handle adapts a handler that returns an error, which it answers with.
func handle(h func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := h(w, r); err != nil {
			writeError(w, err)
		}
	}
}

// discardBody reads what a client sent that a handler does not read, so
// that the connection can be used again.
func discardBody(r *http.Request) { io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20)) }
