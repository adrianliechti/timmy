package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/adrianliechti/roomette"
	"github.com/adrianliechti/roomette/vsock"
	"github.com/gofrs/flock"
	"github.com/moby/moby/api/types/events"
	"golang.org/x/net/http2"
)

// Docker's CLI and Compose build with Buildx, whose docker driver speaks to
// the BuildKit of the daemon over two connections that it hijacks: /grpc,
// for BuildKit's API, and /session, for the session in which the client
// serves the build its files and credentials. The daemon passes both on to
// BuildKit in a guest of its own, the builder, which runs while there are
// builds and a little after.
//
// A build that Docker would keep as an image of its own, with the moby
// exporter, is exported as an OCI archive instead, which BuildKit sends
// through the session. The daemon takes that part of the session for
// itself and loads the archive into timmy's store before the build ends.
// An image that the build pushes, the daemon pushes from there, as timmy
// build does: the builder's localhost is its own, not the host's.

// builderIdle is for how long the builder runs on after its last build.
const builderIdle = 2 * time.Minute

// builderPort is the port of the builder's vsock that each connection to
// BuildKit opens.
const builderPort = 5000

// A buildGuest is the builder: BuildKit in a guest, with the cache of
// timmy build.
type buildGuest struct {
	d *daemon

	mu      sync.Mutex
	run     *builderRun
	users   int
	idle    *time.Timer
	exports map[string]map[int]*buildExport // By session: the exporters whose archives the daemon loads.
}

// A buildExport is an exporter whose archive the daemon loads, for the
// builds that use it, with the names that it pushes then.
type buildExport struct {
	builds int
	push   []string
}

// A builderRun is one run of the builder's guest.
type builderRun struct {
	sockets *vsock.Device
	ready   chan struct{} // Closed once BuildKit answers, or the run failed.
	done    chan struct{} // Closed once the guest has ended.
	err     error         // Why the run failed.
	stop    func()        // Asks the guest to power off.
}

func (d *daemon) builderGuest() *buildGuest {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.builder == nil {
		d.builder = &buildGuest{d: d, exports: map[string]map[int]*buildExport{}}
	}
	return d.builder
}

// acquire returns the builder's run, which it starts when there is none,
// once BuildKit answers. release lets it stop when it has been idle.
func (b *buildGuest) acquire(ctx context.Context) (*builderRun, func(), error) {
	b.mu.Lock()
	if b.run != nil {
		select {
		case <-b.run.done:
			b.run = nil
		default:
		}
	}
	if b.run == nil {
		b.run = b.start()
	}
	run := b.run
	b.users++
	if b.idle != nil {
		b.idle.Stop()
		b.idle = nil
	}
	b.mu.Unlock()
	release := sync.OnceFunc(func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.users--
		if b.users == 0 && b.run == run {
			b.idle = time.AfterFunc(builderIdle, func() {
				b.mu.Lock()
				if b.users > 0 || b.run != run {
					b.mu.Unlock()
					return
				}
				b.run = nil
				b.mu.Unlock()
				run.stop()
			})
		}
	})
	select {
	case <-run.ready:
	case <-ctx.Done():
		release()
		return nil, nil, ctx.Err()
	}
	if run.err != nil {
		release()
		return nil, nil, run.err
	}
	return run, release, nil
}

// start boots the builder's guest, which takes timmy's builder lock for as
// long as it runs.
func (b *buildGuest) start() *builderRun {
	d := b.d
	run := &builderRun{ready: make(chan struct{}), done: make(chan struct{}), sockets: vsock.New()}
	ctx, cancel := context.WithCancel(context.WithoutCancel(d.ctx))
	var once sync.Once
	var control net.Conn
	var controlMu sync.Mutex
	run.stop = func() {
		controlMu.Lock()
		defer controlMu.Unlock()
		if control != nil {
			// The guest powers off once its stream ends.
			control.Close()
		} else {
			cancel()
		}
		go func() {
			select {
			case <-run.done:
			case <-time.After(30 * time.Second):
				cancel()
			}
		}()
	}
	go func() {
		defer close(run.done)
		defer cancel()
		defer run.sockets.Close()
		err := b.boot(ctx, run, func(c net.Conn) {
			controlMu.Lock()
			control = c
			controlMu.Unlock()
			once.Do(func() { close(run.ready) })
			d.logf("the builder runs")
		})
		if err == nil {
			err = errors.New("the builder stopped")
		} else {
			err = fmt.Errorf("the builder stopped: %w", err)
		}
		once.Do(func() {
			run.err = fmt.Errorf("BuildKit: %w", err)
			close(run.ready)
		})
		if ctx.Err() == nil {
			d.logf("%v", err)
		}
	}()
	return run
}

// boot runs the builder's guest until it powers off. ready gets the stream
// that keeps it running, once BuildKit answers.
func (b *buildGuest) boot(ctx context.Context, run *builderRun, ready func(net.Conn)) error {
	d := b.d
	lock := flock.New(filepath.Join(d.state, "builder.lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !locked {
		d.logf("the builder waits for another build of timmy to end")
		if _, err := lock.TryLockContext(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
	defer lock.Close()
	d.logf("starting the builder")
	tmp, err := os.MkdirTemp(d.state, ".builder-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	var disks guestDisks
	defer disks.close()
	kernel, err := disks.boot()
	if err != nil {
		return err
	}
	disk := filepath.Join(d.state, "buildkit.img")
	if err := prepareCacheDisk(disk, tmp, kernel); err != nil {
		return err
	}
	if err := disks.open(disk, false, 0); err != nil {
		return err
	}
	console, err := os.Create(filepath.Join(d.state, "builder.log"))
	if err != nil {
		return err
	}
	defer console.Close()
	// The builder has the size of timmy build's.
	size := buildSize()
	cfg := roomette.Config{Kernel: kernel, Console: console, Disks: disks, Sockets: run.sockets, CPUs: size.cpus, Memory: size.memory}
	cfg.Certificates, _ = hostCertificates()
	ln, err := run.sockets.Listen(0)
	if err != nil {
		return err
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			ready(c)
		}
	}()
	args := append([]string{"env"}, roomette.Proxies(os.Environ())...)
	// The steps of a build trust the host's certificate authorities too.
	args = append(args, fmt.Sprintf("TIMMY_CPUS=%d", cfg.CPUs), "TIMMY_PLATFORMS="+builderPlatforms(), "TIMMY_RUN_CERTIFICATES=1", "/bin/sh", "/run/kw-lower/timmy-worker", "serve")
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = shQuote(arg)
	}
	cfg.InitFiles = initFiles()
	if err := addBuilderFiles(cfg.InitFiles); err != nil {
		return err
	}
	cfg.InitFiles["timmy-job"] = []byte("exec " + strings.Join(quoted, " ") + "\n")
	cfg.InitFiles["timmy-serve"] = []byte(fmt.Sprintf("port=%d\n", ln.Port()))
	cfg.Network, err = roomette.NewNetwork(context.WithoutCancel(ctx))
	if err != nil {
		return err
	}
	defer cfg.Network.Close()
	return roomette.Run(ctx, cfg)
}

// dial opens a connection to BuildKit.
func (r *builderRun) dial(ctx context.Context) (net.Conn, error) {
	return r.sockets.Dial(ctx, builderPort)
}

func (b *buildGuest) close() {
	b.mu.Lock()
	run := b.run
	b.run = nil
	if b.idle != nil {
		b.idle.Stop()
	}
	b.mu.Unlock()
	if run != nil {
		run.stop()
		<-run.done
	}
}

// hijackUpgrade takes the connection of a request that asks for another
// protocol, h2c here, and answers that it switches to it.
func hijackUpgrade(w http.ResponseWriter, r *http.Request) (net.Conn, error) {
	proto := r.Header.Get("Upgrade")
	if proto != "h2c" {
		return nil, badRequest("protocol %q not supported, expected h2c", proto)
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", proto)
	if err := rw.Flush(); err != nil {
		conn.Close()
		return nil, err
	}
	return &bufferedConn{Conn: conn, r: rw.Reader}, nil
}

// bufferedConn is a connection with what was read of it ahead.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// buildGRPC passes BuildKit's API on to the builder.
func (d *daemon) buildGRPC(w http.ResponseWriter, r *http.Request) error {
	b := d.builderGuest()
	run, release, err := b.acquire(r.Context())
	if err != nil {
		return err
	}
	defer release()
	backend, err := run.dial(r.Context())
	if err != nil {
		return err
	}
	defer backend.Close()
	cc, err := (&http2.Transport{AllowHTTP: true}).NewClientConn(backend)
	if err != nil {
		return err
	}
	defer cc.Close()
	conn, err := hijackUpgrade(w, r)
	if err != nil {
		return err
	}
	defer conn.Close()
	(&http2.Server{}).ServeConn(conn, &http2.ServeConnOpts{
		Context: d.ctx,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/moby.buildkit.v1.Control/Solve" {
				b.solve(w, r, cc)
				return
			}
			proxyGRPC(w, r, cc, r.Body)
		}),
	})
	return nil
}

// grpcError answers a gRPC call with an error.
func grpcError(w http.ResponseWriter, code int, err error) {
	w.Header().Set("Content-Type", "application/grpc")
	w.Header().Set("Grpc-Status", strconv.Itoa(code))
	w.Header().Set("Grpc-Message", url.PathEscape(err.Error()))
	w.WriteHeader(http.StatusOK)
}

// The codes of gRPC's statuses that the daemon answers with.
const (
	grpcUnknown     = 2
	grpcUnavailable = 14
)

// proxyGRPC passes a gRPC call on to the other side of cc: its request,
// with body, and the response, its messages as they come, and its trailers.
func proxyGRPC(w http.ResponseWriter, r *http.Request, cc *http2.ClientConn, body io.Reader) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "http://buildkit"+r.URL.Path, body)
	if err != nil {
		grpcError(w, grpcUnknown, err)
		return
	}
	req.Header = r.Header.Clone()
	req.Host = r.Host
	req.ContentLength = -1
	resp, err := cc.RoundTrip(req)
	if err != nil {
		grpcError(w, grpcUnavailable, err)
		return
	}
	defer resp.Body.Close()
	for k, vv := range resp.Header {
		w.Header()[k] = vv
	}
	w.WriteHeader(resp.StatusCode)
	if resp.Header.Get("Grpc-Status") != "" {
		// A response of trailers alone, as gRPC answers an error, is one
		// frame of headers that ends the stream: nothing flushes it before.
		return
	}
	flusher, _ := w.(http.Flusher)
	if flusher != nil {
		flusher.Flush()
	}
	buf := make([]byte, 32<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			break
		}
	}
	for k, vv := range resp.Trailer {
		w.Header()[http.TrailerPrefix+k] = vv
	}
}

// solve passes a build on to BuildKit, with the exporters that keep an
// image in Docker's store replaced by one that the daemon loads into
// timmy's.
func (b *buildGuest) solve(w http.ResponseWriter, r *http.Request, cc *http2.ClientConn) {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		grpcError(w, grpcUnknown, err)
		return
	}
	msg, err := grpcMessage(data)
	if err != nil {
		grpcError(w, grpcUnknown, err)
		return
	}
	rewritten, session, export, push, err := rewriteSolve(msg)
	if err != nil {
		grpcError(w, grpcUnknown, err)
		return
	}
	if export >= 0 {
		b.mu.Lock()
		if b.exports[session] == nil {
			b.exports[session] = map[int]*buildExport{}
		}
		e := b.exports[session][export]
		if e == nil {
			e = &buildExport{}
			b.exports[session][export] = e
		}
		e.builds++
		e.push = append(e.push, push...)
		b.mu.Unlock()
		defer func() {
			b.mu.Lock()
			defer b.mu.Unlock()
			if e.builds--; e.builds == 0 {
				delete(b.exports[session], export)
			}
			if len(b.exports[session]) == 0 {
				delete(b.exports, session)
			}
		}()
	}
	proxyGRPC(w, r, cc, bytes.NewReader(grpcFrame(rewritten)))
}

// loads says whether an archive that BuildKit sends through a session is
// the daemon's to load, and which names it pushes then.
func (b *buildGuest) loads(session string, exporter string) (bool, []string) {
	id, err := strconv.Atoi(exporter)
	if err != nil {
		id = 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	e := b.exports[session][id]
	if e == nil {
		return false, nil
	}
	return true, slices.Clone(e.push)
}

// grpcMessage is the message of a unary call's body: a flag that says that
// it is not compressed, its length, and the message.
func grpcMessage(body []byte) ([]byte, error) {
	if len(body) < 5 || body[0] != 0 {
		return nil, errors.New("invalid or compressed gRPC message")
	}
	n := binary.BigEndian.Uint32(body[1:5])
	if uint32(len(body)-5) < n {
		return nil, errors.New("truncated gRPC message")
	}
	return body[5 : 5+n], nil
}

func grpcFrame(msg []byte) []byte {
	frame := make([]byte, 5, 5+len(msg))
	binary.BigEndian.PutUint32(frame[1:], uint32(len(msg)))
	return append(frame, msg...)
}

// buildSession passes a client's session on to BuildKit, but for the
// archives of the exporters that the daemon took for itself.
func (d *daemon) buildSession(w http.ResponseWriter, r *http.Request) error {
	b := d.builderGuest()
	run, release, err := b.acquire(r.Context())
	if err != nil {
		return err
	}
	defer release()
	id := r.Header.Get("X-Docker-Expose-Session-Uuid")
	if id == "" {
		return badRequest("no session ID")
	}
	backend, err := run.dial(r.Context())
	if err != nil {
		return err
	}
	defer backend.Close()
	bc, err := (&http2.Transport{AllowHTTP: true}).NewClientConn(backend)
	if err != nil {
		return err
	}
	defer bc.Close()
	// The session is a stream of BuildKit's API, which carries the bytes of
	// a connection on which BuildKit calls the client.
	ctx, cancel := context.WithCancel(d.ctx)
	defer cancel()
	upstream, sessionBody := io.Pipe()
	defer sessionBody.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://buildkit/moby.buildkit.v1.Control/Session", upstream)
	if err != nil {
		return err
	}
	req.ContentLength = -1
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("Te", "trailers")
	for k, vv := range r.Header {
		if strings.HasPrefix(strings.ToLower(k), "x-docker-expose-session-") {
			req.Header[strings.ToLower(k)] = vv
		}
	}
	method := "x-docker-expose-session-grpc-method"
	req.Header[method] = append(req.Header[method], "/moby.filesync.v1.FileSend/DiffCopy")
	conn, err := hijackUpgrade(w, r)
	if err != nil {
		return err
	}
	defer conn.Close()
	client, err := (&http2.Transport{AllowHTTP: true}).NewClientConn(conn)
	if err != nil {
		return nil
	}
	defer client.Close()
	resp, err := bc.RoundTrip(req)
	if err != nil {
		d.logf("build session: %v", err)
		return nil
	}
	defer resp.Body.Close()
	stream := &sessionConn{w: sessionBody, r: resp.Body}
	go func() {
		// The client ends its session by closing the connection.
		for !client.State().Closed {
			select {
			case <-time.After(250 * time.Millisecond):
			case <-ctx.Done():
				return
			}
		}
		cancel()
		stream.Close()
	}()
	(&http2.Server{}).ServeConn(stream, &http2.ServeConnOpts{
		Context: ctx,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.EqualFold(r.URL.Path, "/moby.filesync.v1.FileSend/DiffCopy") {
				if ok, push := b.loads(id, r.Header.Get("buildkit-attachable-exporter-id")); ok {
					d.receiveExport(w, r, push)
					return
				}
			}
			proxyGRPC(w, r, client, r.Body)
		}),
	})
	return nil
}

// sessionConn is the connection that a session's stream carries: each
// write a message of bytes, and the bytes of each message that comes.
type sessionConn struct {
	w       *io.PipeWriter
	r       io.Reader
	pending []byte
	once    sync.Once
}

func (c *sessionConn) Read(p []byte) (int, error) {
	for len(c.pending) == 0 {
		var header [5]byte
		if _, err := io.ReadFull(c.r, header[:]); err != nil {
			return 0, err
		}
		msg := make([]byte, binary.BigEndian.Uint32(header[1:]))
		if _, err := io.ReadFull(c.r, msg); err != nil {
			return 0, err
		}
		data, err := protoBytesField(msg, 1)
		if err != nil {
			return 0, err
		}
		c.pending = data
	}
	n := copy(p, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

func (c *sessionConn) Write(p []byte) (int, error) {
	for written := 0; written < len(p); {
		chunk := p[written:min(len(p), written+1<<20)]
		if _, err := c.w.Write(grpcFrame(protoAppendBytes(nil, 1, chunk))); err != nil {
			return written, err
		}
		written += len(chunk)
	}
	return len(p), nil
}

func (c *sessionConn) Close() error {
	c.once.Do(func() { c.w.Close() })
	return nil
}

func (c *sessionConn) LocalAddr() net.Addr                { return sessionAddr{} }
func (c *sessionConn) RemoteAddr() net.Addr               { return sessionAddr{} }
func (c *sessionConn) SetDeadline(t time.Time) error      { return nil }
func (c *sessionConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *sessionConn) SetWriteDeadline(t time.Time) error { return nil }

type sessionAddr struct{}

func (sessionAddr) Network() string { return "buildkit-session" }
func (sessionAddr) String() string  { return "buildkit-session" }

// receiveExport takes an OCI archive that BuildKit sends, its messages of
// bytes, and loads it into the store, and pushes the names of push, before
// it answers.
func (d *daemon) receiveExport(w http.ResponseWriter, r *http.Request, push []string) {
	f, err := os.CreateTemp(d.state, ".export-*.tar")
	if err != nil {
		grpcError(w, grpcUnknown, err)
		return
	}
	defer os.Remove(f.Name())
	err = func() error {
		defer f.Close()
		reader := bufio.NewReader(r.Body)
		for {
			var header [5]byte
			if _, err := io.ReadFull(reader, header[:]); errors.Is(err, io.EOF) {
				return nil
			} else if err != nil {
				return err
			}
			msg := make([]byte, binary.BigEndian.Uint32(header[1:]))
			if _, err := io.ReadFull(reader, msg); err != nil {
				return err
			}
			data, err := protoBytesField(msg, 1)
			if err != nil {
				return err
			}
			if _, err := f.Write(data); err != nil {
				return err
			}
		}
	}()
	if err == nil {
		var out bytes.Buffer
		if err = (Command{Stdout: &out, Stderr: io.Discard}).loadImages(r.Context(), d.imagesDir(), f.Name()); err == nil {
			for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
				if name, ok := strings.CutPrefix(line, "Loaded image: "); ok {
					d.logf("built %s", familiarImage(name))
					d.events.publish(events.ImageEventType, events.ActionTag, name, map[string]string{"name": name})
				}
			}
		}
	}
	for _, name := range push {
		if err != nil {
			break
		}
		var ref string
		if ref, err = localReference(name); err == nil {
			cmd := Command{Name: d.cmd.Name, Stdout: io.Discard, Stderr: io.Discard}
			if err = cmd.pushSaved(r.Context(), d.state, ref, nil); err == nil {
				d.logf("pushed %s", familiarImage(ref))
				d.events.publish(events.ImageEventType, events.ActionPush, ref, map[string]string{"name": ref})
			}
		}
	}
	if err != nil {
		d.logf("load the built image: %v", err)
		grpcError(w, grpcUnknown, err)
		return
	}
	w.Header().Set("Content-Type", "application/grpc")
	w.WriteHeader(http.StatusOK)
	w.Header().Set(http.TrailerPrefix+"Grpc-Status", "0")
}

// The protobuf wire format, as far as the daemon reads and writes
// BuildKit's messages: varints, and fields of bytes, strings and messages.

func protoVarint(b []byte) (uint64, int) {
	var v uint64
	for i := 0; i < len(b) && i < 10; i++ {
		v |= uint64(b[i]&0x7f) << (7 * i)
		if b[i] < 0x80 {
			return v, i + 1
		}
	}
	return 0, 0
}

func protoAppendVarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

func protoAppendBytes(b []byte, num int, data []byte) []byte {
	b = protoAppendVarint(b, uint64(num)<<3|2)
	b = protoAppendVarint(b, uint64(len(data)))
	return append(b, data...)
}

// A protoField is a field of a message: its number, its wire type, the
// field as it is encoded, and for a length-delimited one its data.
type protoField struct {
	num, typ int
	raw      []byte
	data     []byte
}

func protoFields(msg []byte) ([]protoField, error) {
	var fields []protoField
	for i := 0; i < len(msg); {
		start := i
		key, n := protoVarint(msg[i:])
		if n == 0 {
			return nil, errors.New("invalid protobuf message")
		}
		i += n
		f := protoField{num: int(key >> 3), typ: int(key & 7)}
		switch f.typ {
		case 0:
			_, n := protoVarint(msg[i:])
			if n == 0 {
				return nil, errors.New("invalid protobuf varint")
			}
			i += n
		case 1:
			i += 8
		case 5:
			i += 4
		case 2:
			size, n := protoVarint(msg[i:])
			if n == 0 || uint64(len(msg)-i-n) < size {
				return nil, errors.New("invalid protobuf field")
			}
			i += n
			f.data = msg[i : i+int(size)]
			i += int(size)
		default:
			return nil, fmt.Errorf("unsupported protobuf wire type %d", f.typ)
		}
		if i > len(msg) {
			return nil, errors.New("truncated protobuf message")
		}
		f.raw = msg[start:i]
		fields = append(fields, f)
	}
	return fields, nil
}

// protoBytesField is the data of the last field num of a message.
func protoBytesField(msg []byte, num int) ([]byte, error) {
	fields, err := protoFields(msg)
	if err != nil {
		return nil, err
	}
	var data []byte
	for _, f := range fields {
		if f.num == num && f.typ == 2 {
			data = f.data
		}
	}
	return data, nil
}

// protoMapEntry reads an entry of a map<string, string>.
func protoMapEntry(entry []byte) (string, string, error) {
	fields, err := protoFields(entry)
	if err != nil {
		return "", "", err
	}
	var k, v string
	for _, f := range fields {
		switch f.num {
		case 1:
			k = string(f.data)
		case 2:
			v = string(f.data)
		}
	}
	return k, v, nil
}

func protoAppendMap(b []byte, num int, m map[string]string) []byte {
	for k, v := range m {
		var entry []byte
		entry = protoAppendBytes(entry, 1, []byte(k))
		entry = protoAppendBytes(entry, 2, []byte(v))
		b = protoAppendBytes(b, num, entry)
	}
	return b
}

// A buildExporter is an exporter of a SolveRequest.
type buildExporter struct {
	typ   string
	attrs map[string]string
}

// rewriteSolve rewrites BuildKit's SolveRequest: an exporter of type moby,
// Docker's store, or image becomes oci, whose archive the session sends.
// It returns the session of the build, the index of the oci exporter, or
// -1 where there is none, and the names that the build pushes.
func rewriteSolve(msg []byte) ([]byte, string, int, []string, error) {
	fields, err := protoFields(msg)
	if err != nil {
		return nil, "", -1, nil, err
	}
	var exporters []buildExporter
	deprecatedAttrs := map[string]string{}
	var deprecatedType, session string
	var kept []byte
	for _, f := range fields {
		switch f.num {
		case 3:
			deprecatedType = string(f.data)
		case 4:
			k, v, err := protoMapEntry(f.data)
			if err != nil {
				return nil, "", -1, nil, err
			}
			deprecatedAttrs[k] = v
		case 13:
			e := buildExporter{attrs: map[string]string{}}
			sub, err := protoFields(f.data)
			if err != nil {
				return nil, "", -1, nil, err
			}
			for _, s := range sub {
				switch s.num {
				case 1:
					e.typ = string(s.data)
				case 2:
					k, v, err := protoMapEntry(s.data)
					if err != nil {
						return nil, "", -1, nil, err
					}
					e.attrs[k] = v
				}
			}
			exporters = append(exporters, e)
		default:
			if f.num == 5 {
				session = string(f.data)
			}
			kept = append(kept, f.raw...)
		}
	}
	if len(exporters) == 0 && deprecatedType != "" {
		exporters = []buildExporter{{deprecatedType, deprecatedAttrs}}
	}
	var out []buildExporter
	var names, push []string
	docker := false
	for _, e := range exporters {
		switch e.typ {
		case "moby", "image":
			docker = true
			if e.attrs["name"] == "" {
				break
			}
			names = append(names, e.attrs["name"])
			if p, _ := strconv.ParseBool(e.attrs["push"]); p {
				push = append(push, strings.Split(e.attrs["name"], ",")...)
			}
		default:
			out = append(out, e)
		}
	}
	export := -1
	if docker {
		export = len(out)
		attrs := map[string]string{"tar": "true"}
		if len(names) > 0 {
			attrs["name"] = strings.Join(names, ",")
		}
		out = append(out, buildExporter{"oci", attrs})
	}
	for _, e := range out {
		var m []byte
		m = protoAppendBytes(m, 1, []byte(e.typ))
		m = protoAppendMap(m, 2, e.attrs)
		kept = protoAppendBytes(kept, 13, m)
	}
	return kept, session, export, push, nil
}

func (d *daemon) legacyBuild(w http.ResponseWriter, r *http.Request) error {
	return notImplemented("the legacy builder (DOCKER_BUILDKIT=0): build with BuildKit")
}

func (d *daemon) pruneBuildCache(w http.ResponseWriter, r *http.Request) error {
	writeJSON(w, http.StatusOK, map[string]any{"CachesDeleted": []string{}, "SpaceReclaimed": 0})
	return nil
}
