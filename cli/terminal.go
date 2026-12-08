package cli

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/containerd/console"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

type terminal interface {
	Size() (console.WinSize, error)
	SetRaw() error
	DisableEcho() error
	Reset() error
}

func hostTerminal(stdin *os.File, stdout io.Writer, interactive bool) terminal {
	out, _ := stdout.(*os.File)
	file := out
	if interactive {
		file = stdin
	}
	if file == nil {
		return nil
	}
	return openTerminal(file, out)
}

func (s *guestServices) attachInput(o runOptions, stdin *os.File, tty terminal, spec *specs.Spec, setup *strings.Builder) error {
	if o.tty {
		spec.Process.Terminal = true
		size := windowSize(tty)
		if o.resize != nil && o.console.Width > 0 && o.console.Height > 0 {
			size = o.console
		}
		spec.Process.ConsoleSize = &size
		switch {
		case o.resize != nil:
			if _, err := s.start(7, func(c net.Conn) error { return s.forwardWindowChanges(c, o.resize) }); err != nil {
				return err
			}
		case tty != nil:
			if _, err := s.start(7, func(c net.Conn) error { return s.sendWindowChanges(c, tty, size) }); err != nil {
				return err
			}
		}
	}
	if o.input != nil {
		_, err := s.start(6, func(c net.Conn) error { return copyReader(s.ctx, c, o.input) })
		return err
	}
	if !o.interactive {
		setup.WriteString("exec 6</dev/null\n")
		return nil
	}
	_, err := s.start(6, func(c net.Conn) error {
		if tty != nil {
			if err := tty.SetRaw(); err != nil {
				s.cancel(fmt.Errorf("set terminal input mode: %w", err))
				return err
			}
			defer tty.Reset()
		}
		return copyInput(s.ctx, c, stdin)
	})
	return err
}

func windowSize(tty terminal) specs.Box {
	if tty != nil {
		size, err := tty.Size()
		if err == nil && size.Width > 0 && size.Height > 0 {
			return specs.Box{Width: uint(size.Width), Height: uint(size.Height)}
		}
	}
	return specs.Box{Width: 80, Height: 24}
}

// Poll the host size across platforms, including Windows consoles without SIGWINCH.
func (s *guestServices) sendWindowChanges(c net.Conn, tty terminal, last specs.Box) error {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return nil
		case <-ticker.C:
			current := windowSize(tty)
			if current != last {
				if _, err := fmt.Fprintf(c, "%d %d\n", current.Height, current.Width); err != nil {
					return err
				}
				last = current
			}
		}
	}
}

// forwardWindowChanges passes on the sizes that the daemon is given for a
// container's terminal.
func (s *guestServices) forwardWindowChanges(c net.Conn, sizes <-chan specs.Box) error {
	for {
		select {
		case <-s.ctx.Done():
			return nil
		case size := <-sizes:
			if _, err := fmt.Fprintf(c, "%d %d\n", size.Height, size.Width); err != nil {
				return err
			}
		}
	}
}

// copyReader copies input until it ends, or until ctx does, which closes an
// input that can be closed, such as a pipe.
func copyReader(ctx context.Context, dst io.Writer, input io.Reader) error {
	if closer, ok := input.(io.Closer); ok {
		defer context.AfterFunc(ctx, func() { closer.Close() })()
	}
	_, err := io.Copy(dst, input)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func copyInputBytes(ctx context.Context, dst io.Writer, read func([]byte) (int, error)) error {
	buf := make([]byte, 32*1024)
	for ctx.Err() == nil {
		n, err := read(buf)
		if n > 0 {
			if _, e := dst.Write(buf[:n]); e != nil {
				return e
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}
