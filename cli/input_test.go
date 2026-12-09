package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"sync"
	"testing"
	"time"
)

// syncBuffer is a buffer that one goroutine writes and another reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// The copy of a container's input ends when the container does, though it
// waits in a read of a pipe that has nothing to read: a poll on macOS and
// Linux, a cancelled read on Windows. The input stays the caller's, open,
// and nothing more of it is read.
func TestCopyInputCancel(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	ctx, cancel := context.WithCancel(t.Context())
	var got syncBuffer
	done := make(chan error, 1)
	go func() { done <- copyInput(ctx, &got, r) }()
	if _, err := w.Write([]byte("typed")); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); got.String() != "typed" && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if got.String() != "typed" {
		t.Fatalf("copied %q", got.String())
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the copy still waits for input after its container ended")
	}
	if _, err := w.Write([]byte("later")); err != nil {
		t.Fatal(err)
	}
	later := make([]byte, 5)
	if _, err := io.ReadFull(r, later); err != nil || string(later) != "later" {
		t.Fatalf("the input after the copy: %q, %v", later, err)
	}
	if got.String() != "typed" {
		t.Errorf("copied %q after the container ended", got.String())
	}
}

// Input from a pipe is copied to its end.
func TestCopyInputEnd(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	want := bytes.Repeat([]byte("piped "), 20000)
	go func() {
		w.Write(want)
		w.Close()
	}()
	var got syncBuffer
	if err := copyInput(t.Context(), &got, r); err != nil || got.String() != string(want) {
		t.Errorf("from a pipe: %d bytes, %v", len(got.String()), err)
	}
}
