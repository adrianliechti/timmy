package cli

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/adrianliechti/roomette"
	"github.com/adrianliechti/timmy/internal/share"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

//go:embed exec.sh
var execScript string

// errNotStarted is what exec says while a container has no process to run
// another one beside, or no longer.
var errNotStarted = errors.New("the container is not running")

// A guestProcess is what runs in a container's guest beside the container's
// own process: a process of the container, as crun exec starts it, or a
// shell command of the guest, which finds the container's process as
// $TIMMY_PID and its files below /proc/$TIMMY_PID/root.
type guestProcess struct {
	process *specs.Process
	command string

	stdin          io.Reader // Or none: the process reads nothing.
	stdout, stderr io.Writer // Or none: what it writes is dropped.
	resize         <-chan specs.Box
	signals        <-chan string // Signals for it, by name.
	started        func()        // Called once the guest has the request.
}

// exec runs p in the guest and returns its exit status, once it has exited
// and its output has reached the host.
func (s *guestServices) exec(ctx context.Context, p guestProcess) (int, error) {
	request := "GUEST " + p.command
	if p.process != nil {
		data, err := json.Marshal(p.process)
		if err != nil {
			return -1, err
		}
		request = string(data)
	}
	if strings.ContainsAny(request, "\n\x00") {
		return -1, errors.New("a guest command is one line")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(s.ctx, cancel)()
	// The guest opens one stream for each: the output, the errors, the
	// status, the input and the sizes of the terminal.
	var conns [5]net.Conn
	var ports []string
	var accepted sync.WaitGroup
	failed := make(chan error, len(conns))
	// A guest that has the request opens its streams at once.
	waiting, stopWaiting := context.WithTimeout(ctx, 30*time.Second)
	defer stopWaiting()
	for i := range conns {
		ln, err := s.sockets.Listen(0)
		if err != nil {
			return -1, err
		}
		defer ln.Close()
		ports = append(ports, fmt.Sprintf("%d=%d", 3+i, ln.Port()))
		accepted.Go(func() {
			defer context.AfterFunc(waiting, func() { ln.Close() })()
			c, err := ln.Accept()
			ln.Close()
			if err != nil {
				failed <- err
				return
			}
			conns[i] = c
		})
	}
	defer func() {
		for _, c := range conns {
			if c != nil {
				c.Close()
			}
		}
	}()
	s.mu.Lock()
	if s.control == nil {
		s.mu.Unlock()
		cancel()
		accepted.Wait()
		return -1, errNotStarted
	}
	s.execs++
	_, err := fmt.Fprintf(s.control, "EXEC %d %s\n", s.execs, strings.Join(ports, " "))
	s.mu.Unlock()
	if err != nil {
		cancel()
		accepted.Wait()
		return -1, errNotStarted
	}
	accepted.Wait()
	select {
	case err := <-failed:
		if ctx.Err() != nil && s.ctx.Err() != nil {
			return -1, errNotStarted
		}
		return -1, err
	default:
	}
	stdout, stderr, status, stdin, sizes := conns[0], conns[1], conns[2], conns[3], conns[4]
	var mu sync.Mutex // For the status stream, which the signals share.
	if _, err := io.WriteString(status, request+"\n"); err != nil {
		return -1, err
	}
	if p.started != nil {
		p.started()
	}
	var output sync.WaitGroup
	for _, stream := range []struct {
		w io.Writer
		c net.Conn
	}{{p.stdout, stdout}, {p.stderr, stderr}} {
		output.Go(func() { io.Copy(cmpWriter(stream.w), stream.c) })
	}
	go func() {
		if p.stdin != nil {
			io.Copy(stdin, p.stdin)
		}
		stdin.Close()
	}()
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case size := <-p.resize:
				fmt.Fprintf(sizes, "%d %d\n", size.Height, size.Width)
			case signal := <-p.signals:
				mu.Lock()
				fmt.Fprintf(status, "KILL %s\n", signal)
				mu.Unlock()
			}
		}
	}()
	line, err := bufio.NewReader(status).ReadString('\n')
	if err != nil {
		if s.ctx.Err() != nil {
			return -1, errNotStarted
		}
		return -1, fmt.Errorf("exec: %w", err)
	}
	var code int
	if _, err := fmt.Sscanf(line, "EXIT %d\n", &code); err != nil {
		return -1, fmt.Errorf("invalid exec status %q", line)
	}
	// What the process started in the background may hold its output open.
	done := make(chan struct{})
	go func() { output.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
	}
	return code, nil
}

// cmpWriter is w, or io.Discard for none.
func cmpWriter(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}
	return w
}

// mountCopies gives the guest the archives of copies, which the container's
// script unpacks into the container's files before it starts. They are all
// in one directory of the host.
func (s *guestServices) mountCopies(copies []archiveCopy, files map[string][]byte, setup *strings.Builder) error {
	if len(copies) == 0 {
		return nil
	}
	sh, err := share.Open(filepath.Dir(copies[0].Archive), true)
	if err != nil {
		return err
	}
	s.shares = append(s.shares, sh)
	s.mounts = append(s.mounts, roomette.Share{Tag: "copies", FS: sh.FS})
	setup.WriteString("mkdir -p /run/timmy-copies\nmount -t virtiofs -o ro copies /run/timmy-copies\n")
	var list strings.Builder
	for _, c := range copies {
		fmt.Fprintf(&list, "%s %s\n", filepath.Base(c.Archive), c.Dir)
	}
	files["timmy-copies"] = []byte(list.String())
	return nil
}
