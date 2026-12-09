//go:build linux || darwin

package cli

import (
	"os"
	"testing"

	"github.com/containerd/console"
	"golang.org/x/sys/unix"
)

// A pseudoterminal is the host's terminal for a container: with its size,
// raw for an interactive container, without echo for a password, and as it
// was afterwards. A pipe is no terminal.
func TestUnixTerminal(t *testing.T) {
	master, path, err := console.NewPty()
	if err != nil {
		t.Skipf("no pseudoterminal: %v", err)
	}
	defer master.Close()
	f, err := os.OpenFile(path, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := master.Resize(console.WinSize{Height: 30, Width: 90}); err != nil {
		t.Fatal(err)
	}
	tty := hostTerminal(f, f, true)
	if tty == nil {
		t.Fatal("a pseudoterminal is no terminal")
	}
	if size, err := tty.Size(); err != nil || size.Height != 30 || size.Width != 90 {
		t.Errorf("size %+v, %v", size, err)
	}
	if box := windowSize(tty); box.Height != 30 || box.Width != 90 {
		t.Errorf("the guest's console: %+v", box)
	}
	modes := func() *unix.Termios {
		t.Helper()
		m, err := unix.IoctlGetTermios(int(f.Fd()), getTermios)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	before := modes()
	if before.Lflag&(unix.ICANON|unix.ECHO|unix.ISIG) != unix.ICANON|unix.ECHO|unix.ISIG {
		t.Fatalf("a new pseudoterminal's modes %#x", before.Lflag)
	}
	if err := tty.SetRaw(); err != nil {
		t.Fatal(err)
	}
	// The host's output keeps its newlines: containerd/console leaves output
	// processing on.
	if raw := modes(); raw.Lflag&(unix.ICANON|unix.ECHO|unix.ISIG) != 0 || raw.Iflag&unix.ICRNL != 0 {
		t.Errorf("raw modes: local %#x, input %#x", raw.Lflag, raw.Iflag)
	}
	if err := tty.Reset(); err != nil {
		t.Fatal(err)
	}
	if after := modes(); after.Lflag != before.Lflag || after.Iflag != before.Iflag || after.Oflag != before.Oflag {
		t.Errorf("modes after a reset: %+v, before %+v", after, before)
	}
	if err := tty.DisableEcho(); err != nil {
		t.Fatal(err)
	}
	if quiet := modes(); quiet.Lflag&unix.ECHO != 0 || quiet.Lflag&unix.ICANON == 0 {
		t.Errorf("modes without echo: %#x", quiet.Lflag)
	}
	if err := tty.Reset(); err != nil {
		t.Fatal(err)
	}
	if after := modes(); after.Lflag != before.Lflag {
		t.Errorf("modes after a reset: %#x, before %#x", after.Lflag, before.Lflag)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	if tty := hostTerminal(r, w, true); tty != nil {
		t.Error("a pipe is a terminal")
	}
	// Output alone is the terminal of a container that is not interactive.
	if tty := hostTerminal(r, f, false); tty == nil {
		t.Error("the output's terminal is none")
	}
}
