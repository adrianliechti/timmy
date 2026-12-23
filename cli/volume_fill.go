package cli

import (
	"archive/tar"
	"bufio"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/adrianliechti/timmy/internal/share"
	"github.com/gofrs/flock"
)

// volumeFillScript defines fill_volume, with which a container's guest
// sends the host the files of the image for a volume.
//
//go:embed volume_fill.sh
var volumeFillScript string

// claimVolumeFill returns the lock under which an empty named volume is
// filled with the files that the image has where it is mounted, as Docker
// does, or nil for a volume that has files. Two containers that mount the
// volume at once fill it once: the second waits until the first has filled
// it and closed the lock.
func claimVolumeFill(ctx context.Context, dir, name string) (*flock.Flock, error) {
	locks := filepath.Join(dir, ".fill")
	if err := os.MkdirAll(locks, 0755); err != nil {
		return nil, err
	}
	lock := flock.New(filepath.Join(locks, name))
	if _, err := lock.TryLockContext(ctx, 50*time.Millisecond); err != nil {
		return nil, err
	}
	d, err := os.Open(filepath.Join(dir, name))
	if err == nil {
		var entries []os.DirEntry
		entries, err = d.ReadDir(1)
		d.Close()
		if len(entries) > 0 {
			lock.Close()
			return nil, nil
		}
	}
	if err != nil && !errors.Is(err, io.EOF) {
		lock.Close()
		return nil, err
	}
	return lock, nil
}

// receiveVolumeFill copies into the volume at dir what the guest's
// fill_volume sends: a line that says DIR and a tar archive of the
// directory of the image, NONE, or ERROR and why. It answers OK once the
// files are there. own records the owner of a file of the volume as a
// container would see it.
func receiveVolumeFill(c io.ReadWriter, dir string, own func(name string, uid, gid int), chmod func(name string, mode fs.FileMode) error) error {
	r := bufio.NewReader(c)
	line, err := r.ReadString('\n')
	if err != nil {
		return fmt.Errorf("the guest sent no files: %w", err)
	}
	switch line = strings.TrimSuffix(line, "\n"); {
	case line == "DIR":
		root, err := os.OpenRoot(dir)
		if err != nil {
			return err
		}
		err = copyImageDir(r, root, own, chmod)
		root.Close()
		if err != nil {
			return err
		}
	case line == "NONE":
	case strings.HasPrefix(line, "ERROR "):
		return errors.New(strings.TrimPrefix(line, "ERROR "))
	default:
		return fmt.Errorf("invalid guest reply %q", line)
	}
	_, err = io.WriteString(c, "OK\n")
	return err
}

// imageEntryName is the name of an entry of an image's file system,
// relative to its root and with slashes, or "" for the root.
func imageEntryName(name string) string {
	return strings.TrimPrefix(path.Clean("/"+name), "/")
}

// copyImageDir copies a directory of the image's file system, read from a
// tar archive with names relative to it, into dst. The root of dst takes
// the mode and the owner of the directory, as in Docker. Devices and other
// special files are left out, and so are hard links to files that the
// archive does not have. own and chmod are the share's, by names with
// slashes: the share keeps what the host's files do not hold, such as
// modes on Windows. Without chmod, a mode is the host file's alone.
func copyImageDir(archive io.Reader, dst *os.Root, own func(name string, uid, gid int), chmod func(name string, mode fs.FileMode) error) error {
	setMode := func(local, rel string, mode fs.FileMode) error {
		if chmod != nil {
			return chmod(rel, mode)
		}
		return dst.Chmod(local, mode)
	}
	// A directory gets its mode and times once what it holds is there.
	type dirInfo struct {
		name, rel string
		mode      fs.FileMode
		time      time.Time
	}
	var dirs []dirInfo
	copied := map[string]bool{}
	tr := tar.NewReader(archive)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		rel := imageEntryName(h.Name)
		if rel == "" {
			rel = "."
			if h.Typeflag != tar.TypeDir {
				continue
			}
		}
		local := filepath.FromSlash(rel)
		mode := h.FileInfo().Mode() & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
		if parent := filepath.Dir(local); parent != "." && h.Typeflag != tar.TypeDir {
			if err := dst.MkdirAll(parent, 0700); err != nil {
				return err
			}
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if rel != "." {
				if err := dst.MkdirAll(local, 0700); err != nil {
					return err
				}
			}
			dirs = append(dirs, dirInfo{local, rel, mode, h.ModTime})
		case tar.TypeReg:
			f, err := dst.OpenFile(local, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			if closeErr := f.Close(); err == nil {
				err = closeErr
			}
			if err == nil {
				err = setMode(local, rel, mode)
			}
			if err == nil {
				err = dst.Chtimes(local, h.ModTime, h.ModTime)
			}
			if err != nil {
				return err
			}
			copied[rel] = true
		case tar.TypeSymlink:
			if err := share.Symlink(dst, h.Linkname, local); err != nil {
				return err
			}
		case tar.TypeLink:
			old := imageEntryName(h.Linkname)
			if !copied[old] {
				continue
			}
			if err := dst.Link(filepath.FromSlash(old), local); err != nil {
				return err
			}
		default:
			continue
		}
		if h.Uid != 0 || h.Gid != 0 {
			own(rel, h.Uid, h.Gid)
		}
	}
	// The owner keeps the right to write to a directory: the share writes as
	// the user who runs timmy, for whom root's override does not hold.
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		if err := setMode(d.name, d.rel, d.mode|0200); err != nil {
			return err
		}
		if err := dst.Chtimes(d.name, d.time, d.time); err != nil {
			return err
		}
	}
	return nil
}
