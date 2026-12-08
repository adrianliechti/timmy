package cli

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The API version that the daemon speaks, and the oldest that a client may
// ask for. Docker 29's CLI wants 1.44 or newer of a daemon.
const (
	apiVersion    = "1.47"
	apiMinVersion = "1.24"
)

// An apiError is an error with the status of its HTTP response.
type apiError struct {
	status int
	err    error
}

func (e apiError) Error() string { return e.err.Error() }
func (e apiError) Unwrap() error { return e.err }

func notFound(format string, args ...any) error {
	return apiError{http.StatusNotFound, fmt.Errorf(format, args...)}
}
func conflict(format string, args ...any) error {
	return apiError{http.StatusConflict, fmt.Errorf(format, args...)}
}
func badRequest(format string, args ...any) error {
	return apiError{http.StatusBadRequest, fmt.Errorf(format, args...)}
}
func notImplemented(what string) error {
	return apiError{http.StatusNotImplemented, fmt.Errorf("%s is not supported by timmy", what)}
}

// errNotModified is a request that changes nothing, such as starting a
// container that runs.
var errNotModified = apiError{http.StatusNotModified, errors.New("not modified")}

// writeError answers with the error as Docker does: its status, and the
// message as JSON.
func writeError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	var e apiError
	if errors.As(err, &e) {
		status = e.status
	}
	if status == http.StatusNotModified {
		w.WriteHeader(status)
		return
	}
	writeJSON(w, status, map[string]string{"message": err.Error()})
}

// jsonEncoder writes JSON as Docker does, without escaping HTML.
func jsonEncoder(w io.Writer) *json.Encoder {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	jsonEncoder(w).Encode(v)
}

// readJSON reads a request's body into v. An empty body leaves v as it is.
func readJSON(r *http.Request, v any) error {
	data, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, v); err != nil {
		return badRequest("invalid JSON: %v", err)
	}
	return nil
}

// boolParam is a query parameter that is true, as Docker reads one: 1, true
// or anything but 0, false and nothing.
func boolParam(r *http.Request, name string) bool {
	v := strings.ToLower(r.URL.Query().Get(name))
	return v != "" && v != "0" && v != "false" && v != "no"
}

// filters are the filters parameter of a list: each name with the values
// that one of match.
type filters map[string][]string

func parseFilters(r *http.Request) (filters, error) {
	raw := r.URL.Query().Get("filters")
	f := filters{}
	if raw == "" {
		return f, nil
	}
	// The values are a set, {"label":{"a=b":true}}, or in older clients a
	// list.
	var sets map[string]map[string]bool
	if err := json.Unmarshal([]byte(raw), &sets); err == nil {
		for name, values := range sets {
			for value, on := range values {
				if on {
					f[name] = append(f[name], value)
				}
			}
		}
		return f, nil
	}
	var lists map[string][]string
	if err := json.Unmarshal([]byte(raw), &lists); err != nil {
		return nil, badRequest("invalid filters %q", raw)
	}
	return lists, nil
}

// match says whether a value that a filter is given matches: true where the
// filter has no values.
func (f filters) match(name string, ok func(value string) bool) bool {
	values, given := f[name]
	if !given {
		return true
	}
	for _, v := range values {
		if ok(v) {
			return true
		}
	}
	return false
}

// labels matches the label filters: a name alone, or name=value.
func (f filters) labels(labels map[string]string) bool {
	for _, want := range f["label"] {
		name, value, withValue := strings.Cut(want, "=")
		have, ok := labels[name]
		if !ok || (withValue && have != value) {
			return false
		}
	}
	for _, want := range f["label!"] {
		name, value, withValue := strings.Cut(want, "=")
		if have, ok := labels[name]; ok && (!withValue || have == value) {
			return false
		}
	}
	return true
}

// The streams of a container as Docker numbers them in a multiplexed stream.
const (
	streamStdin  = 0
	streamStdout = 1
	streamStderr = 2
)

// muxWriter writes each write as a frame of Docker's multiplexed stream: a
// header with the stream and the length, then the data.
type muxWriter struct {
	mu *sync.Mutex
	w  io.Writer
	id byte
}

func (m muxWriter) Write(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for written := 0; written < len(p); {
		chunk := p[written:min(len(p), written+1<<20)]
		var header [8]byte
		header[0] = m.id
		binary.BigEndian.PutUint32(header[4:], uint32(len(chunk)))
		if _, err := m.w.Write(header[:]); err != nil {
			return written, err
		}
		if _, err := m.w.Write(chunk); err != nil {
			return written, err
		}
		written += len(chunk)
	}
	return len(p), nil
}

// streams returns the writers of the output and the errors of a container
// for a client: multiplexed, or with a terminal both as they are.
func streams(w io.Writer, tty bool) (stdout, stderr io.Writer) {
	if tty {
		shared := &sharedWriter{dst: w}
		return shared, shared
	}
	var mu sync.Mutex
	return muxWriter{&mu, w, streamStdout}, muxWriter{&mu, w, streamStderr}
}

const (
	rawStream         = "application/vnd.docker.raw-stream"
	multiplexedStream = "application/vnd.docker.multiplexed-stream"
)

// hijack takes the connection of a request, as attach and exec start do, and
// answers that it is now the container's streams. It returns what the client
// sent after its request with the connection.
func hijack(w http.ResponseWriter, r *http.Request, tty bool) (net.Conn, *bufio.Reader, error) {
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, nil, err
	}
	if err := answerHijack(rw.Writer, r, tty); err != nil {
		conn.Close()
		return nil, nil, err
	}
	return conn, rw.Reader, nil
}

// answerHijack answers a request whose connection was taken.
func answerHijack(w *bufio.Writer, r *http.Request, tty bool) error {
	contentType := multiplexedStream
	if tty {
		contentType = rawStream
	}
	if r.Header.Get("Upgrade") != "" {
		fmt.Fprintf(w, "HTTP/1.1 101 UPGRADED\r\nContent-Type: %s\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n", contentType)
	} else {
		fmt.Fprintf(w, "HTTP/1.1 200 OK\r\nContent-Type: %s\r\n\r\n", contentType)
	}
	return w.Flush()
}

// gate holds writes back until it opens.
type gate struct {
	open chan struct{}
	w    io.Writer
}

func (g *gate) Write(p []byte) (int, error) {
	<-g.open
	return g.w.Write(p)
}

// closeWrite ends what goes to the client of a hijacked connection, while it
// may still send.
func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite()
		return
	}
	c.Close()
}

// flushWriter flushes the response after each write, for a stream of JSON
// messages.
type flushWriter struct {
	w  http.ResponseWriter
	rc *http.ResponseController
}

func newFlushWriter(w http.ResponseWriter) *flushWriter {
	return &flushWriter{w, http.NewResponseController(w)}
}

func (f *flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if err == nil {
		err = f.rc.Flush()
	}
	return n, err
}

// versionPrefix is the API version that a request's path may start with.
var versionPrefix = regexp.MustCompile(`^/v(\d+\.\d+)(/|$)`)

// versionLess compares two API versions such as 1.47.
func versionLess(a, b string) bool {
	parse := func(v string) (int, int) {
		major, minor, _ := strings.Cut(v, ".")
		x, _ := strconv.Atoi(major)
		y, _ := strconv.Atoi(minor)
		return x, y
	}
	ax, ay := parse(a)
	bx, by := parse(b)
	return ax < bx || (ax == bx && ay < by)
}

// dockerTime is a time as Docker writes it in an inspect: RFC 3339 with
// nanoseconds, and the zero time as 0001-01-01T00:00:00Z.
func dockerTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}
