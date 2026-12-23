package share

import (
	"encoding/binary"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/Microsoft/go-winio"
	"github.com/adrianliechti/roomette/virtiofs"
	"golang.org/x/sys/windows"
)

// A Windows directory also understands the Linux links that WSL stores
// on NTFS. Windows does not follow these. The guest's kernel follows the
// target returned by Readlink, including absolute paths in the container.
type directory struct {
	*virtiofs.Dir
	root *os.Root
}

func newDirectory(name string) (*directory, error) {
	dir, err := virtiofs.NewDir(name)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(name)
	if err != nil {
		dir.Close()
		return nil, err
	}
	return &directory{dir, root}, nil
}

func (d *directory) Close() error {
	return errors.Join(d.root.Close(), d.Dir.Close())
}

func (d *directory) Symlink(target, name string, as virtiofs.Owner) error {
	err := d.Dir.Symlink(target, name, as)
	if !errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
		return err
	}
	if err := makeLXLink(d.root, target, name); err != nil {
		return err
	}
	d.SetOwner(name, as)
	return nil
}

// Symlink makes a link while filling a volume from an image. As for a
// guest's symlink(2), prefer a native link when the user can make one.
func Symlink(root *os.Root, target, name string) error {
	err := root.Symlink(target, name)
	if errors.Is(err, windows.ERROR_PRIVILEGE_NOT_HELD) {
		return makeLXLink(root, target, name)
	}
	return err
}

// makeLXLink puts the Linux path as it is in an LX reparse point. Create
// the file exclusively in the share and set the tag on that open file.
func makeLXLink(root *os.Root, target, name string) error {
	if target == "" || strings.IndexByte(target, 0) >= 0 {
		return virtiofs.EINVAL
	}
	if len(target) > windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE-12 {
		return virtiofs.ENAMETOOLONG
	}
	b := winio.EncodeReparsePoint(&winio.ReparsePoint{IsLxSymlink: true, Target: target})
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	var n uint32
	if err := windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_REPARSE_POINT, &b[0], uint32(len(b)), nil, 0, &n, nil); err != nil {
		if made, e := f.Stat(); e == nil {
			if now, e := root.Lstat(name); e == nil && os.SameFile(made, now) {
				root.Remove(name)
			}
		}
		return &os.PathError{Op: "symlink", Path: name, Err: err}
	}
	return nil
}

const lxSymlink = 0xa000001d // IO_REPARSE_TAG_LX_SYMLINK

func (d *directory) lxTarget(name string) (string, bool) {
	f, err := d.root.OpenFile(name, os.O_RDONLY|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return "", false
	}
	defer f.Close()
	var b [windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE]byte
	var n uint32
	err = windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_GET_REPARSE_POINT, nil, 0, &b[0], uint32(len(b)), &n, nil)
	// Eight bytes of header, the four-byte format version, then the
	// target. Never try to decode any other kind of reparse point.
	if err != nil || n <= 12 || n > uint32(len(b)) || binary.LittleEndian.Uint32(b[:]) != lxSymlink ||
		uint32(binary.LittleEndian.Uint16(b[4:])) != n-8 || binary.LittleEndian.Uint32(b[8:]) != 2 {
		return "", false
	}
	link, err := winio.DecodeReparsePoint(b[:n])
	if err != nil || link.Target == "" {
		return "", false
	}
	return link.Target, true
}

func (d *directory) Stat(name string) (virtiofs.Attr, error) {
	a, err := d.Dir.Stat(name)
	// Dir reports an unknown reparse point as a regular file. The link
	// itself has no data in its default stream.
	if err == nil && a.Mode&virtiofs.ModeType == virtiofs.ModeRegular && a.Size == 0 {
		if target, ok := d.lxTarget(name); ok {
			a.Mode, a.Size = virtiofs.ModeSymlink|0777, uint64(len(target))
		}
	}
	return a, err
}

func (d *directory) Readlink(name string) (string, error) {
	target, err := d.Dir.Readlink(name)
	if err != nil {
		if _, e := filepath.Localize(name); e == nil {
			if link, ok := d.lxTarget(name); ok {
				return link, nil
			}
		}
	}
	return target, err
}

// Like a native link, an LX link can change owners but has no mode or
// times for Dir to change through the path to its target.
func (d *directory) SetAttr(name string, file virtiofs.File, set virtiofs.SetAttr) error {
	if file == nil && (set.Mode != nil || set.Atime != nil || set.Mtime != nil) {
		if a, err := d.Stat(name); err == nil && a.Mode&virtiofs.ModeType == virtiofs.ModeSymlink {
			set.Mode, set.Atime, set.Mtime = nil, nil, nil
		}
	}
	return d.Dir.SetAttr(name, file, set)
}

func (d *directory) ReadDir(name string) ([]virtiofs.Entry, error) {
	local, err := filepath.Localize(name)
	if err != nil {
		return nil, virtiofs.ENOENT
	}
	f, err := d.root.Open(local)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	list, err := f.Readdir(-1)
	if err != nil {
		return nil, err
	}
	entries := make([]virtiofs.Entry, 0, len(list))
	for _, info := range list {
		mode := virtiofs.Mode(info.Mode()) & virtiofs.ModeType
		// Windows returns sizes and reparse tags with the listing. Only
		// irregular entries and empty files (including the guest's sockets
		// and FIFOs) need the share's view of their type.
		if info.Mode()&os.ModeIrregular != 0 || mode == virtiofs.ModeRegular && info.Size() == 0 {
			a, err := d.Stat(path.Join(name, info.Name()))
			if err != nil {
				continue
			}
			mode = a.Mode & virtiofs.ModeType
		}
		entries = append(entries, virtiofs.Entry{Name: info.Name(), Mode: mode})
	}
	return entries, nil
}
