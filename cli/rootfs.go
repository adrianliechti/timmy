package cli

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/adrianliechti/roomette"
	"github.com/adrianliechti/roomette/vsock"
	"github.com/gofrs/flock"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/klauspost/compress/gzip"
	"github.com/moby/sys/user"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

//go:embed rootfs.sh
var rootfsScript string

// rootfsDiskSize is the size of an image's disk, and so of the root file
// system of its containers. The file is sparse: it takes the space of the
// image's files.
const rootfsDiskSize = 64 << 30

// imageAccounts is what the host reads of an image's files: its
// /etc/passwd and /etc/group, for the user that a container runs as. They
// are kept beside the image's disk, as JSON.
type imageAccounts struct {
	Passwd []byte `json:"passwd,omitempty"`
	Group  []byte `json:"group,omitempty"`
	// Error is why one of them is missing although the image has it.
	Error string `json:"error,omitempty"`
}

// user returns who name is in the image: a user or UID, optionally
// followed by :GROUP or :GID. Without a name it is root.
func (accounts imageAccounts) user(name string) (specs.User, error) {
	var id specs.User
	if name == "" {
		return id, nil
	}
	if accounts.Error != "" {
		return id, errors.New(accounts.Error)
	}
	u, err := user.GetExecUser(name, nil, bytes.NewReader(accounts.Passwd), bytes.NewReader(accounts.Group))
	if err != nil {
		return id, fmt.Errorf("image user %q: %w", name, err)
	}
	id.UID, id.GID = uint32(u.Uid), uint32(u.Gid)
	for _, g := range u.Sgids {
		id.AdditionalGids = append(id.AdditionalGids, uint32(g))
	}
	return id, nil
}

// accountFileMax is the size of the largest /etc/passwd or /etc/group that
// is kept.
const accountFileMax = 16 << 20

// rootfsDisk returns the disk that the containers of an image start from,
// an ext4 file system with the image's files in container/rootfs, and the
// image's accounts. The first time the image runs, a guest unpacks it onto
// the disk while the host merges its layers. The disk is kept in the rootfs
// directory of the state, named by the image's digest, until it is pruned.
// Containers only read it: each writes to an overlay of its own.
func (cmd Command) rootfsDisk(ctx context.Context, state string, img v1.Image, tmp string) (string, imageAccounts, error) {
	var accounts imageAccounts
	digest, err := img.Digest()
	if err != nil {
		return "", accounts, err
	}
	dir := filepath.Join(state, "rootfs")
	if err = os.MkdirAll(dir, 0700); err != nil {
		return "", accounts, err
	}
	base := filepath.Join(dir, digest.Hex)
	path := base + ".img"
	defer pruneRootfs(dir, path)
	// The modification time records the last use. The accounts are written
	// before the disk: the image is there once its disk is.
	used := func() bool {
		now := time.Now()
		if os.Chtimes(path, now, now) != nil {
			return false
		}
		data, err := os.ReadFile(base + ".json")
		return err == nil && json.Unmarshal(data, &accounts) == nil
	}
	if used() {
		return path, accounts, nil
	}
	// The services of a project start at the same time: the first unpacks
	// the image, and the others wait for it.
	lock := flock.New(base + ".lock")
	if _, err := lock.TryLockContext(ctx, 50*time.Millisecond); err != nil {
		return "", accounts, err
	}
	defer lock.Close()
	if used() {
		return path, accounts, nil
	}
	var disks guestDisks
	defer disks.close()
	kernel, err := disks.boot()
	if err != nil {
		return "", accounts, err
	}
	// The guest keeps its own changes on a data disk of its own, the
	// second, which is the one that it mounts: the image's disk is made
	// from the same template.
	data := filepath.Join(tmp, "unpack.img")
	if err = prepareCacheDisk(data, tmp, kernel); err != nil {
		return "", accounts, err
	}
	if err = disks.open(data, false, 0); err != nil {
		return "", accounts, err
	}
	f, err := os.CreateTemp(dir, ".timmy-*")
	if err != nil {
		return "", accounts, err
	}
	defer os.Remove(f.Name())
	template, err := roomette.DataDiskTemplate(kernel)
	if err == nil {
		err = sizeSparseDisk(f, rootfsDiskSize)
	}
	if err == nil {
		err = roomette.Seed(f, template)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", accounts, err
	}
	if err = disks.open(f.Name(), false, 0); err != nil {
		return "", accounts, err
	}
	// Nothing of the guest's is kept if it does not finish: its flushes need
	// not wait for the drive. The image's disk is flushed once, at the end.
	for i := range disks {
		disks[i].Sync = roomette.SyncNone
	}
	// The guest reads the image's files from a stream, as the host merges
	// the layers.
	sockets := vsock.New()
	defer sockets.Close()
	ln, err := sockets.Listen(0)
	if err != nil {
		return "", accounts, err
	}
	defer ln.Close()
	guestCtx, stop := context.WithCancel(ctx)
	defer stop()
	type result struct {
		accounts imageAccounts
		err      error
		image    bool // The error is the image's, not the guest's.
	}
	streamed := make(chan result, 1)
	go func() {
		w := newGuestWriter(guestCtx, ln)
		a, err := streamRootfs(w, img)
		if closeErr := w.Close(); err == nil {
			err = closeErr
		}
		streamed <- result{a, err, w.err == nil}
	}()
	files := initFiles()
	files["timmy-rootfs"] = []byte(rootfsScript)
	files["timmy-job"] = fmt.Appendf(nil, "exec kwbox vsock open 3=%d -- /bin/sh /run/kw-lower/timmy-rootfs\n", ln.Port())
	var console bytes.Buffer
	err = roomette.Run(guestCtx, roomette.Config{Kernel: kernel, Console: &console, Disks: disks, Sockets: sockets, InitFiles: files})
	ln.Close()
	stop()
	r := <-streamed
	switch {
	case err != nil && ctx.Err() != nil:
	case r.err != nil && r.image:
		// The guest stopped because the stream ended.
		err = r.err
	case err != nil:
		out := console.Bytes()
		fmt.Fprint(cmd.Stderr, string(out[max(0, len(out)-8192):]))
	default:
		err = r.err
	}
	if err != nil {
		return "", accounts, fmt.Errorf("unpack the image: %w", err)
	}
	accounts = r.accounts
	err = disks[2].File.Sync()
	disks.close()
	disks = nil
	if err != nil {
		return "", accounts, err
	}
	err = writeAtomic(base+".json", func(w io.Writer) error { return json.NewEncoder(w).Encode(accounts) })
	if err != nil {
		return "", accounts, err
	}
	return path, accounts, os.Rename(f.Name(), path)
}

// guestWriter writes to a stream to a guest from a goroutine of its own, a
// megabyte at a time. A write to a guest takes about as long for a few bytes
// as for a megabyte, until a CPU of the guest has taken it, and the writer
// need not wait for that, nor for the guest to boot and connect, up to
// guestWriterQueue megabytes.
type guestWriter struct {
	chunk  []byte
	queue  chan []byte
	done   chan struct{}
	failed chan struct{}
	err    error // Of the stream, once failed or done is closed.
}

const guestWriterQueue = 32

// newGuestWriter writes to the first stream that ln accepts, until ctx is
// done.
func newGuestWriter(ctx context.Context, ln net.Listener) *guestWriter {
	g := &guestWriter{queue: make(chan []byte, guestWriterQueue), done: make(chan struct{}), failed: make(chan struct{})}
	go func() {
		defer close(g.done)
		c, err := ln.Accept()
		if err == nil {
			defer c.Close()
			defer context.AfterFunc(ctx, func() { c.Close() })()
		}
		for chunk := range g.queue {
			if err == nil {
				_, err = c.Write(chunk)
			}
			if err != nil && g.err == nil {
				g.err = err
				close(g.failed)
			}
		}
		if err != nil && g.err == nil {
			g.err = err
			close(g.failed)
		}
	}()
	return g
}

func (g *guestWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		select {
		case <-g.failed:
			return n - len(p), g.err
		default:
		}
		if g.chunk == nil {
			g.chunk = make([]byte, 0, 1<<20)
		}
		k := copy(g.chunk[len(g.chunk):cap(g.chunk)], p)
		g.chunk, p = g.chunk[:len(g.chunk)+k], p[k:]
		if len(g.chunk) == cap(g.chunk) {
			g.queue <- g.chunk
			g.chunk = nil
		}
	}
	return n, nil
}

// Close writes what is left and waits until it is written.
func (g *guestWriter) Close() error {
	if len(g.chunk) > 0 {
		g.queue <- g.chunk
	}
	close(g.queue)
	<-g.done
	return g.err
}

// streamRootfs writes the image's file system to w as a tar archive: its
// layers merged, without what a later layer removed. It returns the
// accounts that it finds there.
func streamRootfs(w io.Writer, img v1.Image) (imageAccounts, error) {
	var accounts imageAccounts
	flat := mutate.Extract(gzipLayers{img})
	defer flat.Close()
	// What the archive reader takes goes on to w as it is.
	tr := tar.NewReader(io.TeeReader(flat, w))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return accounts, err
		}
		// Each file comes once, as its upper layer has it.
		var keep *[]byte
		switch imageEntryName(h.Name) {
		case "etc/passwd":
			keep = &accounts.Passwd
		case "etc/group":
			keep = &accounts.Group
		}
		switch {
		case keep == nil || h.Typeflag != tar.TypeReg:
		case h.Size > accountFileMax:
			accounts.Error = fmt.Sprintf("image %s is too large", h.Name)
		default:
			if *keep, err = io.ReadAll(tr); err != nil {
				return accounts, err
			}
		}
	}
	// The end of the archive, and an error that ended it, which comes after.
	_, err := io.Copy(w, flat)
	return accounts, err
}

// gzipLayers is an image whose gzip layers are decompressed with
// klauspost's gzip, which takes two thirds of the time of the standard
// library's.
type gzipLayers struct{ v1.Image }

func (img gzipLayers) Layers() ([]v1.Layer, error) {
	layers, err := img.Image.Layers()
	for i, layer := range layers {
		layers[i] = gzipLayer{layer}
	}
	return layers, err
}

type gzipLayer struct{ v1.Layer }

func (l gzipLayer) Uncompressed() (io.ReadCloser, error) {
	rc, err := l.Compressed()
	if err != nil {
		return nil, err
	}
	r := bufio.NewReader(rc)
	if magic, _ := r.Peek(2); !bytes.Equal(magic, []byte{0x1f, 0x8b}) {
		rc.Close()
		return l.Layer.Uncompressed()
	}
	zr, err := gzip.NewReader(r)
	if err != nil {
		rc.Close()
		return nil, err
	}
	return struct {
		io.Reader
		io.Closer
	}{zr, rc}, nil
}

// keptRootfs is rootfsDisk for a container that keeps its root file system
// in dir, as one of the daemon's does: dir holds a link to the image's disk
// and its accounts, as the container's delta needs that disk for as long as
// it lives, whether or not the disk stays in the cache.
func (cmd Command) keptRootfs(ctx context.Context, state string, img v1.Image, dir, tmp string) (string, imageAccounts, error) {
	var accounts imageAccounts
	digest, err := img.Digest()
	if err != nil {
		return "", accounts, err
	}
	// The accounts are written after the link: the disk is there once they
	// are.
	base := filepath.Join(dir, digest.Hex)
	if data, err := os.ReadFile(base + ".json"); err == nil && json.Unmarshal(data, &accounts) == nil {
		if _, err := os.Stat(base + ".img"); err == nil {
			return base + ".img", accounts, nil
		}
	}
	path, accounts, err := cmd.rootfsDisk(ctx, state, img, tmp)
	if err != nil {
		return "", accounts, err
	}
	if err = os.Remove(base + ".img"); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", accounts, err
	}
	if err = os.Link(path, base+".img"); err != nil {
		return "", accounts, fmt.Errorf("keep the image's disk: %w", err)
	}
	err = writeAtomic(base+".json", func(w io.Writer) error { return json.NewEncoder(w).Encode(accounts) })
	return base + ".img", accounts, err
}

// rootfsOverlay is the disk of a container's root file system: an overlay
// of the image's disk at path, with what the container changes in delta.
// Without keep, delta is new, and the container's changes go when it
// stops. With keep, they stay in delta, which holds those of its earlier
// runs. close closes both files.
func rootfsOverlay(path, delta string, keep bool) (disk roomette.Disk, close func(), err error) {
	image, err := os.Open(path)
	if err != nil {
		return disk, nil, err
	}
	flag := os.O_RDWR | os.O_CREATE
	if !keep {
		flag |= os.O_TRUNC
	}
	f, err := os.OpenFile(delta, flag, 0600)
	if err != nil {
		image.Close()
		return disk, nil, err
	}
	close = func() { f.Close(); image.Close() }
	info, err := image.Stat()
	var kept os.FileInfo
	if err == nil {
		kept, err = f.Stat()
	}
	if err != nil {
		close()
		return disk, nil, err
	}
	// The ID is the image's digest, and the version of its disk's layout.
	base := roomette.OverlayBase{Image: image, Size: info.Size(), ID: "timmy rootfs 1 " + filepath.Base(path)}
	var overlay *roomette.Overlay
	if kept.Size() > 0 {
		overlay, err = roomette.OpenOverlay(f, base)
	} else {
		overlay, err = roomette.NewOverlay(f, base, info.Size())
	}
	if err != nil {
		close()
		return disk, nil, err
	}
	// A flush of a container that is not kept need not wait for the drive.
	// One that is kept is as safe as the guest's own data disk.
	sync := roomette.SyncNone
	if keep {
		sync = roomette.SyncOrdered
	}
	return roomette.Disk{Overlay: overlay, Sync: sync}, close, nil
}
