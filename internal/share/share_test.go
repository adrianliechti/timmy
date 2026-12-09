package share

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/adrianliechti/roomette/virtiofs"
)

func TestFileExport(t *testing.T) {
	source := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(source, []byte("value"), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(source, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.FileMount() {
		t.Fatal("a file's share is not a file mount")
	}
	for _, name := range []string{"..", "config", "file/x"} {
		if _, err := s.FS.Stat(name); err == nil {
			t.Fatalf("the share has %q", name)
		}
	}
	entries, err := s.FS.ReadDir(".")
	if err != nil || len(entries) != 1 || entries[0].Name != "file" {
		t.Fatalf("entries: %v, %v", entries, err)
	}
	if a, err := s.FS.Stat("file"); err != nil || a.Size != 5 || a.Mode&virtiofs.ModeType != virtiofs.ModeRegular {
		t.Fatalf("attributes: %+v, %v", a, err)
	}
	if _, err = s.FS.Open("file", virtiofs.ReadWrite); !errors.Is(err, virtiofs.EROFS) {
		t.Fatalf("rw open: %v", err)
	}
	size := uint64(0)
	if err = s.FS.SetAttr("file", nil, virtiofs.SetAttr{Size: &size}); !errors.Is(err, virtiofs.EROFS) {
		t.Fatalf("truncate: %v", err)
	}
	f, err := s.FS.Open("file", virtiofs.ReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(source, []byte("fresh"), 0600); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 5)
	if _, err = f.ReadAt(b, 0); err != nil || string(b) != "fresh" {
		t.Fatalf("live read: %q (%v)", b, err)
	}

	// A writable file is written, truncated and given an owner, and gets
	// no neighbours.
	w, err := Open(source, false)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	f, err = w.FS.Open("file", virtiofs.ReadWrite|virtiofs.Truncate)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("written"), 0); err != nil {
		t.Fatal(err)
	}
	uid := uint32(70)
	if err := w.FS.SetAttr("file", nil, virtiofs.SetAttr{UID: &uid}); err != nil {
		t.Fatal(err)
	}
	if a, err := w.FS.Stat("file"); err != nil || a.UID != 70 || a.Size != 7 {
		t.Fatalf("attributes after a write: %+v, %v", a, err)
	}
	if b, err := os.ReadFile(source); err != nil || string(b) != "written" {
		t.Fatalf("the host's file: %q (%v)", b, err)
	}
	if _, err := w.FS.Create("other", virtiofs.WriteOnly, 0644, virtiofs.Owner{}); !errors.Is(err, virtiofs.EROFS) {
		t.Fatalf("create beside the file: %v", err)
	}
}

func TestDirectoryExport(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "share")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "private"), []byte("private"), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.FileMount() {
		t.Fatal("a directory's share is a file mount")
	}
	f, err := s.FS.Create("temp", virtiofs.ReadWrite, 0644, virtiofs.Owner{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteAt([]byte("changed"), 0); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err = s.FS.Rename("temp", "result", 0); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "result"))
	if err != nil || string(b) != "changed" {
		t.Fatalf("live write: %q (%v)", b, err)
	}
	if err = os.Symlink("..", filepath.Join(dir, "outside")); err != nil {
		t.Skipf("creating symlink: %v", err)
	}
	if _, err = s.FS.Stat("outside/private"); err == nil {
		t.Fatal("the share reaches the host through a symlink")
	}
	if _, err = s.FS.Open("outside/private", virtiofs.ReadOnly); err == nil {
		t.Fatal("the share opens a host file through a symlink")
	}
}

// The guest sets the owners of files, which on the host all stay with the
// user who runs it.
func TestOwners(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	owner := func(fs virtiofs.FS, name string) [2]uint32 {
		t.Helper()
		a, err := fs.Stat(name)
		if err != nil {
			t.Fatal(err)
		}
		return [2]uint32{a.UID, a.GID}
	}
	root, user := virtiofs.Owner{}, virtiofs.Owner{UID: 70, GID: 70}
	if err := s.FS.Mkdir("before", 0755, root); err != nil {
		t.Fatal(err)
	}
	// As a database image does: take the directory, then write to it as
	// the user that owns it now.
	uid := uint32(70)
	if err := s.FS.SetAttr(".", nil, virtiofs.SetAttr{UID: &uid}); err != nil {
		t.Fatalf("chown: %v", err)
	}
	if err := s.FS.Mkdir("base", 0700, user); err != nil {
		t.Fatal(err)
	}
	f, err := s.FS.Create("base/version", virtiofs.ReadWrite, 0600, user)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	for name, want := range map[string][2]uint32{".": {70, 0}, "before": {0, 0}, "base": {70, 70}, "base/version": {70, 70}} {
		if got := owner(s.FS, name); got != want {
			t.Errorf("owner of %q: %v, want %v", name, got, want)
		}
	}
	// An owner moves with its file.
	s.Own("base/version", 1000, 100)
	if err := s.FS.Rename("base", "data", 0); err != nil {
		t.Fatal(err)
	}
	if got := owner(s.FS, "data/version"); got != [2]uint32{1000, 100} {
		t.Fatalf("owner after a rename: %v", got)
	}
	// Another container that mounts the directory sees the same owners,
	// and changes none if its mount is read-only.
	again, err := Open(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := owner(again.FS, "data"); got != [2]uint32{70, 70} {
		t.Fatalf("owner in a second share: %v", got)
	}
	if err := again.FS.SetAttr(".", nil, virtiofs.SetAttr{UID: &uid}); !errors.Is(err, virtiofs.EROFS) {
		t.Fatalf("chown in a read-only share: %v", err)
	}
	// A container of the project that starts when the others have ended
	// finds the owners too.
	s.Close()
	again.Close()
	later, err := Open(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer later.Close()
	if got := owner(later.FS, "data/version"); got != [2]uint32{1000, 100} {
		t.Fatalf("owner in a later share: %v", got)
	}
	// On the host nothing changed hands. Windows has a read-only attribute
	// alone, which a file that the user may write lacks.
	want := fs.FileMode(0600)
	if runtime.GOOS == "windows" {
		want = 0666
	}
	if info, err := os.Stat(filepath.Join(dir, "data", "version")); err != nil || info.Mode().Perm() != want {
		t.Fatalf("file on the host: %v, %v", info, err)
	}
}

// A share is of the directory that has the name when it is opened, also
// while an earlier share holds the directory that had it before.
func TestDirectoryReplaced(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "d")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	first, err := Open(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if err := os.Rename(dir, dir+".old"); err != nil {
		if runtime.GOOS == "windows" {
			// Windows renames no directory that a program holds open, as
			// the share does: no other directory takes its name.
			t.Skipf("Windows keeps the name of a directory that a share holds: %v", err)
		}
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	second, err := Open(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if _, err := second.FS.Stat("new"); err != nil {
		t.Fatalf("the later share is of the directory that was replaced: %v", err)
	}
	if _, err := first.FS.Stat("new"); err == nil {
		t.Fatal("the earlier share is of the new directory")
	}
}

// The owner that a guest gives a file share is the file's for the next
// share of it too.
func TestFileOwnerKept(t *testing.T) {
	source := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(source, []byte("value"), 0600); err != nil {
		t.Fatal(err)
	}
	uid, gid := uint32(70), uint32(71)
	for i, want := range [][2]uint32{{0, 0}, {70, 71}} {
		s, err := Open(source, false)
		if err != nil {
			t.Fatal(err)
		}
		a, err := s.FS.Stat("file")
		if err != nil || [2]uint32{a.UID, a.GID} != want {
			t.Fatalf("share %d: owner %d:%d, want %v: %v", i, a.UID, a.GID, want, err)
		}
		if err := s.FS.SetAttr("file", nil, virtiofs.SetAttr{UID: &uid, GID: &gid}); err != nil {
			t.Fatal(err)
		}
		s.Close()
	}
}

// A mode that the share gives a file, the top's too, is the guest's on
// every host and outlasts the share: on Windows, whose files only say
// whether they may be written, the share keeps the rest. A volume filled
// from an image keeps the image's modes so, and its scripts run.
func TestChmod(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"bin/script", "data"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	modes := map[string]fs.FileMode{".": 0o750, "bin": 0o711, "bin/script": 0o755, "data": 0o640}
	s, err := Open(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	for name, mode := range modes {
		if err := s.Chmod(name, mode); err != nil {
			t.Fatalf("chmod %s: %v", name, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	again, err := Open(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	for name, mode := range modes {
		if a, err := again.FS.Stat(name); err != nil || a.Mode&0o7777 != uint32(mode) {
			t.Errorf("%s: mode %o, %v; want %o", name, a.Mode&0o7777, err, mode)
		}
	}

	file := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	single, err := Open(file, false)
	if err != nil {
		t.Fatal(err)
	}
	defer single.Close()
	if err := single.Chmod("file", 0o644); err == nil {
		t.Error("a file's share took a mode")
	}
}
