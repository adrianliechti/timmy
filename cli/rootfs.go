package cli

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/adrianliechti/roomette"
	"github.com/gofrs/flock"
)

//go:embed rootfs.sh
var rootfsScript string

// rootfsDiskSize is the size of an image's disk, and so of the root file
// system of its containers. The file is sparse: it takes the space of the
// image's files.
const rootfsDiskSize = 64 << 30

// rootfsDisk returns the disk that the containers of an image start from:
// an ext4 file system with the image's files in container/rootfs. A guest
// unpacks the flattened image onto it the first time the image runs, and
// the disk is kept beside the flattened image, which it is pruned with.
// Containers only read it: each writes to an overlay of its own.
func (cmd Command) rootfsDisk(ctx context.Context, archive, tmp string) (string, error) {
	base := strings.TrimSuffix(archive, ".tar")
	path := base + ".img"
	// The modification time records the last use.
	now := time.Now()
	if err := os.Chtimes(path, now, now); !os.IsNotExist(err) {
		return path, err
	}
	// The services of a project start at the same time: the first unpacks
	// the image, and the others wait for it.
	lock := flock.New(base + ".lock")
	if _, err := lock.TryLockContext(ctx, 50*time.Millisecond); err != nil {
		return "", err
	}
	defer lock.Close()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		return path, err
	}
	var disks guestDisks
	defer disks.close()
	kernel, err := disks.boot()
	if err != nil {
		return "", err
	}
	// The guest keeps its own changes on a data disk of its own, the
	// second, which is the one that it mounts: the image's disk is made
	// from the same template.
	data := filepath.Join(tmp, "unpack.img")
	if err = prepareCacheDisk(data, tmp, kernel); err != nil {
		return "", err
	}
	if err = disks.open(data, false, 0); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".timmy-*")
	if err != nil {
		return "", err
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
		return "", err
	}
	if err = disks.open(f.Name(), false, 0); err != nil {
		return "", err
	}
	if err = disks.open(archive, true, 0); err != nil {
		return "", err
	}
	// Nothing of the guest's is kept if it does not finish: its flushes need
	// not wait for the drive. The image's disk is flushed once, at the end.
	for i := range disks {
		disks[i].Sync = roomette.SyncNone
	}
	files := initFiles()
	files["timmy-job"] = []byte(rootfsScript)
	var console bytes.Buffer
	err = roomette.Run(ctx, roomette.Config{Kernel: kernel, Console: &console, Disks: disks, InitFiles: files})
	if err != nil {
		if ctx.Err() == nil {
			out := console.Bytes()
			fmt.Fprint(cmd.Stderr, string(out[max(0, len(out)-8192):]))
		}
		return "", fmt.Errorf("unpack the image: %w", err)
	}
	err = disks[2].File.Sync()
	disks.close()
	disks = nil
	if err != nil {
		return "", err
	}
	return path, os.Rename(f.Name(), path)
}

// rootfsOverlay is the disk of a container's root file system: an overlay
// of the image's disk at path, with what the container changes in delta, a
// new file. close closes both files.
func rootfsOverlay(path, delta string) (disk roomette.Disk, close func(), err error) {
	image, err := os.Open(path)
	if err != nil {
		return disk, nil, err
	}
	f, err := os.Create(delta)
	if err != nil {
		image.Close()
		return disk, nil, err
	}
	close = func() { f.Close(); image.Close() }
	info, err := image.Stat()
	if err != nil {
		close()
		return disk, nil, err
	}
	// The ID is the image's digest, and the version of its disk's layout.
	base := roomette.OverlayBase{Image: image, Size: info.Size(), ID: "timmy rootfs 1 " + filepath.Base(path)}
	overlay, err := roomette.NewOverlay(f, base, info.Size())
	if err != nil {
		close()
		return disk, nil, err
	}
	// The container's changes go when it stops: a flush need not wait for
	// the drive.
	return roomette.Disk{Overlay: overlay, Sync: roomette.SyncNone}, close, nil
}
