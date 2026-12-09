// Package share gives a container a host directory or file as a virtio-fs
// share.
package share

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sync"

	"github.com/adrianliechti/roomette/virtiofs"
)

// A Share is one mount of a host directory or file in a container. Its FS
// is what the container's guest mounts.
//
// A directory is served by a virtiofs.Dir, which confines the guest to the
// directory. A file is the only entry of a directory of its own, which the
// guest mounts and binds the file from.
type Share struct {
	// FS is the share's file system. It refuses every change if the share
	// is read-only.
	FS virtiofs.FS

	source *source
	file   *os.File
	once   sync.Once
}

// A source is a host directory with the shares that are open for it.
//
// On the host every file belongs to the user who runs the guest, and stays
// so. The owners that guests set are kept for as long as the process runs,
// for all shares of the directory: a container that takes ownership of a
// directory before it drops its privileges can then write to it, and so can
// the next container of the same project. A later process finds the files to
// be root's again.
type source struct {
	// info is the directory as it was when dir was opened: another
	// directory may have its name since.
	info os.FileInfo
	// dir serves the shares that are open. While there are none it is
	// closed, which removes the files that stood for the guests' sockets
	// and FIFOs, and owners holds what it kept of owners.
	dir    *virtiofs.Dir
	shares int
	owners map[string]virtiofs.Owner
}

var (
	mu      sync.Mutex
	sources = map[string]*source{}
	// fileOwners is the owner that guests gave a file that is a share by
	// itself, kept like a directory's owners.
	fileOwners = map[string]virtiofs.Owner{}
)

// sourceKey is what a source is kept under: two names for one directory or
// file share its owners.
func sourceKey(name string) string {
	if resolved, err := filepath.EvalSymlinks(name); err == nil {
		name = resolved
	}
	key, _ := filepath.Abs(name)
	return key
}

// Open returns a share of a host directory or regular file. Close it after
// the guest has stopped.
func Open(name string, readonly bool) (*Share, error) {
	info, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	switch {
	case info.IsDir():
		return openDir(name, info, readonly)
	case info.Mode().IsRegular():
		flag := os.O_RDWR
		if readonly {
			flag = os.O_RDONLY
		}
		f, err := os.OpenFile(name, flag, 0)
		if err != nil {
			return nil, err
		}
		s := &Share{FS: &single{f: f, key: sourceKey(name)}, file: f}
		if readonly {
			s.FS = virtiofs.ReadOnlyFS(s.FS)
		}
		return s, nil
	}
	return nil, fmt.Errorf("volume source %q must be a directory or regular file", name)
}

func openDir(name string, info os.FileInfo, readonly bool) (*Share, error) {
	key := sourceKey(name)
	mu.Lock()
	defer mu.Unlock()
	src := sources[key]
	if src == nil || !os.SameFile(src.info, info) {
		// New, or another directory has the name now: the one that was
		// open stays with the shares that have it.
		src = &source{info: info}
		sources[key] = src
	}
	if src.dir == nil {
		dir, err := virtiofs.NewDir(name)
		if err != nil {
			return nil, err
		}
		for file, owner := range src.owners {
			dir.SetOwner(file, owner)
		}
		src.dir, src.owners = dir, nil
	}
	src.shares++
	s := &Share{FS: src.dir, source: src}
	if readonly {
		s.FS = virtiofs.ReadOnlyFS(src.dir)
	}
	return s, nil
}

// FileMount reports whether the share is a file: the entry "file" of the
// directory that the guest mounts.
func (s *Share) FileMount() bool { return s.file != nil }

// Own records the owner of a file of a directory share, as the guest's chown
// does. name is relative to the directory, with slashes.
func (s *Share) Own(name string, uid, gid int) {
	if s.source == nil {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	if s.source.dir != nil {
		s.source.dir.SetOwner(path.Clean(name), virtiofs.Owner{UID: uint32(uid), GID: uint32(gid)})
	}
}

// Chmod gives a file of a directory share a mode, as the guest's chmod
// does: the host file's, and what the host's files do not hold of modes,
// as on Windows, where they only say whether a file may be written, the
// share keeps for the guest. name is relative to the directory, with
// slashes.
func (s *Share) Chmod(name string, mode fs.FileMode) error {
	if s.source == nil {
		return errors.ErrUnsupported
	}
	mu.Lock()
	defer mu.Unlock()
	if s.source.dir == nil {
		return os.ErrClosed
	}
	m := virtiofs.Mode(mode) & 0o7777
	return s.source.dir.SetAttr(path.Clean(name), nil, virtiofs.SetAttr{Mode: &m})
}

func (s *Share) Close() error {
	var err error
	s.once.Do(func() {
		if s.file != nil {
			err = s.file.Close()
			return
		}
		mu.Lock()
		defer mu.Unlock()
		src := s.source
		if src.shares--; src.shares == 0 {
			src.owners = src.dir.Owners()
			err = src.dir.Close()
			src.dir = nil
		}
	})
	return err
}

// single is the file system of a file share: a directory whose only entry,
// "file", is the host's file. It holds the file open, so the container keeps
// the file that it was given, whatever takes its name on the host.
type single struct {
	f   *os.File
	key string // what the file's owner is kept under (fileOwners)
}

const entry = "file"

func (s *single) attr() (virtiofs.Attr, error) {
	info, err := s.f.Stat()
	if err != nil {
		return virtiofs.Attr{}, err
	}
	mu.Lock()
	owner := fileOwners[s.key]
	mu.Unlock()
	t := info.ModTime()
	return virtiofs.Attr{Mode: virtiofs.Mode(info.Mode()), UID: owner.UID, GID: owner.GID, Size: uint64(info.Size()),
		Atime: t, Mtime: t, Ctime: t}, nil
}

func (s *single) Stat(name string) (virtiofs.Attr, error) {
	switch name {
	case ".":
		return virtiofs.Attr{Mode: virtiofs.ModeDir | 0555}, nil
	case entry:
		return s.attr()
	}
	return virtiofs.Attr{}, virtiofs.ENOENT
}

func (s *single) ReadDir(name string) ([]virtiofs.Entry, error) {
	if name != "." {
		return nil, virtiofs.ENOTDIR
	}
	return []virtiofs.Entry{{Name: entry, Mode: virtiofs.ModeRegular}}, nil
}

func (s *single) Open(name string, flags virtiofs.OpenFlags) (virtiofs.File, error) {
	if name != entry {
		return nil, virtiofs.ENOENT
	}
	if flags&virtiofs.Truncate != 0 {
		if err := s.f.Truncate(0); err != nil {
			return nil, err
		}
	}
	return opened{s}, nil
}

func (s *single) SetAttr(name string, _ virtiofs.File, set virtiofs.SetAttr) error {
	if name != entry {
		return virtiofs.EROFS
	}
	if set.Size != nil {
		if err := s.f.Truncate(int64(*set.Size)); err != nil {
			return err
		}
	}
	if set.Mode != nil {
		if err := s.f.Chmod(os.FileMode(*set.Mode & 0777)); err != nil {
			return err
		}
	}
	// The file's times are not changed: the host has no way to set them
	// through an open file, and the name may be another file's by now.
	mu.Lock()
	owner := fileOwners[s.key]
	if set.UID != nil {
		owner.UID = *set.UID
	}
	if set.GID != nil {
		owner.GID = *set.GID
	}
	fileOwners[s.key] = owner
	mu.Unlock()
	return nil
}

// The directory has its one entry for good.
func (s *single) Readlink(string) (string, error) { return "", virtiofs.EINVAL }
func (s *single) Create(string, virtiofs.OpenFlags, uint32, virtiofs.Owner) (virtiofs.File, error) {
	return nil, virtiofs.EROFS
}
func (s *single) Mkdir(string, uint32, virtiofs.Owner) error         { return virtiofs.EROFS }
func (s *single) Mknod(string, uint32, uint32, virtiofs.Owner) error { return virtiofs.EROFS }
func (s *single) Symlink(string, string, virtiofs.Owner) error       { return virtiofs.EROFS }
func (s *single) Link(string, string) error                          { return virtiofs.EROFS }
func (s *single) Unlink(string) error                                { return virtiofs.EROFS }
func (s *single) Rmdir(string) error                                 { return virtiofs.EROFS }
func (s *single) Rename(string, string, uint32) error                { return virtiofs.EROFS }
func (s *single) StatFS() (virtiofs.StatFS, error) {
	return virtiofs.StatFS{BlockSize: 4096, NameLength: 255}, nil
}

// opened is the file as one of the guest's open files. The share keeps the
// host's file open for all of them.
type opened struct{ s *single }

func (o opened) ReadAt(p []byte, off int64) (int, error)  { return o.s.f.ReadAt(p, off) }
func (o opened) WriteAt(p []byte, off int64) (int, error) { return o.s.f.WriteAt(p, off) }
func (o opened) Sync() error                              { return o.s.f.Sync() }
func (o opened) Close() error                             { return nil }
func (o opened) Stat() (virtiofs.Attr, error)             { return o.s.attr() }
