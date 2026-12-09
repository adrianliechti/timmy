package cli

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// A volume's source is a name or a path of the host's: on Windows also
// with a drive, backslashes, or a share of the network, whose colons are
// not the separator of the target.
func TestVolumeSources(t *testing.T) {
	type want struct {
		source, target  string
		readonly, named bool
	}
	specs := map[string]want{
		"data:/data":              {"data", "/data", false, true},
		"./config:/etc/config:ro": {"./config", "/etc/config", true, false},
		"../up:/up":               {"../up", "/up", false, false},
		".:/work/":                {".", "/work", false, false},
	}
	rejected := []string{"data:relative", "data:/", "/data", "data:/data:copy", "two words:/data"}
	if runtime.GOOS == "windows" {
		specs[`C:\src:/src`] = want{`C:\src`, "/src", false, false}
		specs[`C:\src\app:/src:ro`] = want{`C:\src\app`, "/src", true, false}
		specs[`c:/Users/me/src:/src`] = want{`c:/Users/me/src`, "/src", false, false}
		specs[`D:\:/mnt/d`] = want{`D:\`, "/mnt/d", false, false}
		specs[`.\config:/etc/config`] = want{`.\config`, "/etc/config", false, false}
		specs[`..\up:/up`] = want{`..\up`, "/up", false, false}
		specs[`\\server\share\data:/data`] = want{`\\server\share\data`, "/data", false, false}
		rejected = append(rejected, `C:\src`, `C:src:/src`)
	} else {
		specs["/srv/www:/var/www:ro"] = want{"/srv/www", "/var/www", true, false}
		rejected = append(rejected, `C:\src:/src`, `.\config:/etc/config`)
	}
	for spec, want := range specs {
		v, err := parseVolume(spec)
		if err != nil || v.source != want.source || v.target != want.target || v.readonly != want.readonly || v.named != want.named {
			t.Errorf("%s: %+v, %v; want %+v", spec, v, err, want)
		}
	}
	for _, spec := range rejected {
		if v, err := parseVolume(spec); err == nil {
			t.Errorf("%s: accepted as %+v", spec, v)
		}
	}
}

// A disk of the guest is sparse on every system's file system: it takes
// what is written to it, not its size.
func TestSparseDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "disk.img")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	const size = 4 << 30
	if err := sizeSparseDisk(f, size); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("written"), size/2); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() != size {
		t.Fatalf("disk of %v bytes, %v", info.Size(), err)
	}
	if used := allocated(path, info); used <= 0 || used > 64<<20 {
		t.Errorf("the disk takes %d bytes of the drive", used)
	}
}

// The files of a build context keep their modes in the guest. Windows has
// no execute bit to keep: there they are executable, as Docker's CLI makes
// them, and only their owner writes them.
func TestContextModes(t *testing.T) {
	dir := t.TempDir()
	for name, mode := range map[string]os.FileMode{"run.sh": 0755, "data.txt": 0644, "readonly.txt": 0444} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "sub"), 0750); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(dir, "readonly.txt"), 0600) })
	var archive bytes.Buffer
	if err := writeContext(t.Context(), job{ContextDir: dir}, &archive, ""); err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"run.sh": 0755, "data.txt": 0644, "readonly.txt": 0444, "sub": 0750}
	if runtime.GOOS == "windows" {
		want = map[string]int64{"run.sh": 0755, "data.txt": 0755, "readonly.txt": 0555, "sub": 0755}
	}
	tr := tar.NewReader(&archive)
	got := map[string]int64{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got[h.Name] = h.Mode & 0o7777
	}
	for name, mode := range want {
		if got[name] != mode {
			t.Errorf("%s: mode %o, want %o", name, got[name], mode)
		}
	}
	if len(got) != len(want) {
		t.Errorf("context: %v", got)
	}
}

// The state is in the user's home, unless TIMMY_HOME names another
// directory, which may be relative.
func TestStateDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("TIMMY_HOME", "")
	if dir, err := stateDir(); err != nil || dir != filepath.Join(home, ".timmy") {
		t.Errorf("state %q, %v; want %q", dir, err, filepath.Join(home, ".timmy"))
	}
	t.Setenv("TIMMY_HOME", filepath.Join("relative", "state"))
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if dir, err := stateDir(); err != nil || dir != filepath.Join(wd, "relative", "state") {
		t.Errorf("relative TIMMY_HOME: %q, %v", dir, err)
	}
}
