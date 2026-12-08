package cli

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

// A flattened image is written once and reused, and only the ones used last
// are kept.
func TestFlatRootfs(t *testing.T) {
	state := t.TempDir()
	img, err := random.Image(1024, 2)
	if err != nil {
		t.Fatal(err)
	}
	path, err := flatRootfs(state, img)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || info.Size() == 0 {
		t.Fatalf("flattened image: %v", err)
	}
	// A second run finds the file as the first one left it.
	if err := os.WriteFile(path, []byte("kept"), 0600); err != nil {
		t.Fatal(err)
	}
	again, err := flatRootfs(state, img)
	if err != nil || again != path {
		t.Fatalf("second run: %q, %v", again, err)
	}
	if got, _ := os.ReadFile(path); string(got) != "kept" {
		t.Fatalf("the image was flattened again: %q", got)
	}

	// The files of older images than the ones kept go, and so does what an
	// interrupted run left behind, but not what a run may still be writing.
	// An image was used when any of its files was: its disk, here, for the
	// first.
	dir := filepath.Dir(path)
	old := time.Now().Add(-48 * time.Hour)
	file := func(i int, suffix string) string { return filepath.Join(dir, fmt.Sprintf("%064d%s", i, suffix)) }
	for i := range rootfsCacheEntries + 3 {
		for _, suffix := range []string{".tar", ".img", ".lock"} {
			if err := os.WriteFile(file(i, suffix), nil, 0600); err != nil {
				t.Fatal(err)
			}
			used := old.Add(time.Duration(i) * time.Minute)
			switch {
			case suffix == ".lock":
				used = old
			case i == 0 && suffix == ".img":
				used = old.Add(time.Hour)
			}
			os.Chtimes(file(i, suffix), used, used)
		}
	}
	stale, writing := filepath.Join(dir, ".timmy-stale"), filepath.Join(dir, ".timmy-writing")
	os.WriteFile(stale, nil, 0600)
	os.WriteFile(writing, nil, 0600)
	os.Chtimes(stale, old, old)
	if _, err := flatRootfs(state, img); err != nil {
		t.Fatal(err)
	}
	left, _ := filepath.Glob(filepath.Join(dir, "*.tar"))
	if len(left) != rootfsCacheEntries {
		t.Fatalf("%d flattened images are kept, want %d", len(left), rootfsCacheEntries)
	}
	kept := []string{path, writing}
	for _, suffix := range []string{".tar", ".img", ".lock"} {
		kept = append(kept, file(0, suffix), file(rootfsCacheEntries+2, suffix))
	}
	for _, name := range kept {
		if _, err := os.Stat(name); err != nil {
			t.Errorf("removed %s", filepath.Base(name))
		}
	}
	for _, name := range []string{file(1, ".tar"), file(1, ".img"), file(1, ".lock"), stale} {
		if _, err := os.Stat(name); err == nil {
			t.Errorf("kept %s", filepath.Base(name))
		}
	}
}

// testLayer is a layer of the files that tar entries make.
func testLayer(t *testing.T, entries []tarEntry) v1.Layer {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, e := range entries {
		h := e.Header
		h.Size = int64(len(e.data))
		if h.Mode == 0 {
			h.Mode = 0644
		}
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(e.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b.Bytes())), nil })
	if err != nil {
		t.Fatal(err)
	}
	return layer
}

type tarEntry struct {
	tar.Header
	data []byte
}

// A container's root has the image's files as they are in its layers: their
// owners, modes, extended attributes and capabilities, hard links, devices
// and FIFOs, without what a later layer removed. What one container changes,
// no other one sees, nor the next one of the image, also when two run at
// once.
func TestGuestRootfs(t *testing.T) {
	if os.Getenv("TIMMY_TEST_GUEST") != "1" {
		t.Skip("set TIMMY_TEST_GUEST=1 to boot Roomette")
	}
	testRegistry(t)
	if os.Getenv("TIMMY_HOME") == "" {
		t.Setenv("TIMMY_HOME", t.TempDir())
	}
	probe := filepath.Join(t.TempDir(), "probe")
	build := exec.CommandContext(t.Context(), "go", "build", "-ldflags=-s -w", "-o", probe, filepath.Join("testdata", "rootfs-probe.go"))
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build the probe: %s (%v)", out, err)
	}
	program, err := os.ReadFile(probe)
	if err != nil {
		t.Fatal(err)
	}
	// cap_net_raw, effective and permitted: struct vfs_cap_data, version 2.
	capability := []byte{1, 0, 0, 2, 0, 0x20, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	attrs := func(a map[string]string) map[string]string {
		records := map[string]string{}
		for k, v := range a {
			records["SCHILY.xattr."+k] = v
		}
		return records
	}
	first := testLayer(t, []tarEntry{
		{tar.Header{Name: "probe", Mode: 0755}, program},
		{tar.Header{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0755}, nil},
		{tar.Header{Name: "etc/passwd"}, []byte("root:x:0:0:root:/root:/bin/sh\napp:x:1000:1000::/home/app:/bin/sh\n")},
		{tar.Header{Name: "etc/group"}, []byte("root:x:0:\napp:x:1000:\nstaff:x:50:app\n")},
		{tar.Header{Name: "owned/", Typeflag: tar.TypeDir, Mode: 0750, Uid: 1000, Gid: 1000}, nil},
		{tar.Header{Name: "owned/file", Mode: 0640, Uid: 1000, Gid: 1000}, []byte("app's")},
		{tar.Header{Name: "caps", Mode: 0755, PAXRecords: attrs(map[string]string{"security.capability": string(capability), "user.note": "kept"})}, []byte("capable")},
		{tar.Header{Name: "hard1"}, []byte("one file")},
		{tar.Header{Name: "hard2", Typeflag: tar.TypeLink, Linkname: "hard1"}, nil},
		{tar.Header{Name: "null", Typeflag: tar.TypeChar, Mode: 0666, Devmajor: 1, Devminor: 3}, nil},
		{tar.Header{Name: "fifo", Typeflag: tar.TypeFifo, Mode: 0600}, nil},
		{tar.Header{Name: "suid", Mode: 04755}, []byte("set-user-ID")},
		{tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "hard1"}, nil},
		{tar.Header{Name: "gone"}, []byte("removed by the next layer")},
		{tar.Header{Name: "dir/", Typeflag: tar.TypeDir, Mode: 0755}, nil},
		{tar.Header{Name: "dir/old"}, []byte("hidden by the next layer")},
		// What fills a volume, through links, as /var/run goes to /run.
		{tar.Header{Name: "srv/", Typeflag: tar.TypeDir, Mode: 0755}, nil},
		{tar.Header{Name: "srv/www/", Typeflag: tar.TypeDir, Mode: 0750, Uid: 33, Gid: 33}, nil},
		{tar.Header{Name: "srv/www/index.html", Mode: 0644, Uid: 33, Gid: 33}, []byte("hello")},
		{tar.Header{Name: "srv/www/locked/", Typeflag: tar.TypeDir, Mode: 0555}, nil},
		{tar.Header{Name: "srv/www/locked/file", Mode: 0444}, []byte("fixed")},
		{tar.Header{Name: "srv/www/same", Typeflag: tar.TypeLink, Linkname: "srv/www/index.html"}, nil},
		{tar.Header{Name: "srv/www/null", Typeflag: tar.TypeChar, Mode: 0666, Devmajor: 1, Devminor: 3}, nil},
		{tar.Header{Name: "srv/www/abs", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}, nil},
		{tar.Header{Name: "web", Typeflag: tar.TypeSymlink, Linkname: "srv/www"}, nil},
		{tar.Header{Name: "var/", Typeflag: tar.TypeDir, Mode: 0755}, nil},
		{tar.Header{Name: "var/site", Typeflag: tar.TypeSymlink, Linkname: "../web"}, nil},
		{tar.Header{Name: "loop", Typeflag: tar.TypeSymlink, Linkname: "loop"}, nil},
	})
	second := testLayer(t, []tarEntry{
		{tar.Header{Name: ".wh.gone"}, nil},
		{tar.Header{Name: "dir/", Typeflag: tar.TypeDir, Mode: 0755}, nil},
		{tar.Header{Name: "dir/.wh..wh..opq"}, nil},
		{tar.Header{Name: "dir/new"}, []byte("new")},
	})
	img, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{Architecture: "arm64", OS: "linux"})
	if err != nil {
		t.Fatal(err)
	}
	if img, err = mutate.AppendLayers(img, first, second); err != nil {
		t.Fatal(err)
	}
	const tag = "registry.example.test/rootfs:v1"
	if err := remote.Write(name.MustParseReference(tag), img, remote.WithAuthFromKeychain(authn.DefaultKeychain)); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		var stdout, stderr bytes.Buffer
		if err := (Command{Stdout: &stdout, Stderr: &stderr}).Run(t.Context(), append([]string{"run", "--rm"}, args...)); err != nil {
			t.Fatalf("run %v: %v\n%s%s", args, err, &stdout, &stderr)
		}
		return stdout.String()
	}
	list := []string{tag, "/probe", "list", "/caps", "/owned", "/owned/file", "/hard1", "/hard2", "/null", "/fifo", "/suid", "/link", "/gone", "/dir/old", "/dir/new", "/new"}
	want := []string{
		"/caps 100755 0:0 links=1 \"capable\" security.capability=0100000200200000000000000000000000000000 user.note=6b657074\n",
		"/owned 40750 1000:1000 links=2\n",
		"/owned/file 100640 1000:1000 links=1 \"app's\"\n",
		"/hard1 100644 0:0 links=2 \"one file\"\n",
		"/hard2 100644 0:0 links=2 \"one file\"\n",
		"/null 20666 0:0 links=1 dev=1:3\n",
		"/fifo 10600 0:0 links=1\n",
		"/suid 104755 0:0 links=1 \"set-user-ID\"\n",
		"/link 120777 0:0 links=1 -> hard1\n",
		"/gone: no such file or directory\n",
		"/dir/old: no such file or directory\n",
		"/dir/new 100644 0:0 links=1 \"new\"\n",
		"/new: no such file or directory\n",
		"hard links are one file: true\n",
	}
	check := func(when string) {
		t.Helper()
		if got := run(list...); got != strings.Join(want, "") {
			t.Fatalf("%s, the container sees:\n%s\nnot:\n%s", when, got, strings.Join(want, ""))
		}
	}
	check("at first")
	if got := run(tag, "/probe", "change", "first"); got != "/hard1 \"changed through hard2\"\n/new \"first\"\n" {
		t.Fatalf("a container changed its root: %s", got)
	}
	check("after a container changed its own")
	// Two at once.
	var wg sync.WaitGroup
	for _, content := range []string{"one", "two"} {
		wg.Go(func() {
			var stdout, stderr bytes.Buffer
			err := (Command{Stdout: &stdout, Stderr: &stderr}).Run(t.Context(), []string{"run", "--rm", tag, "/probe", "change", content})
			if want := "/hard1 \"changed through hard2\"\n/new \"" + content + "\"\n"; err != nil || stdout.String() != want {
				t.Errorf("container %s: %v, %q%s", content, err, &stdout, &stderr)
			}
		})
	}
	wg.Wait()
	check("after two containers at once")
	if got := run("--read-only", tag, "/probe", "read-only"); !strings.Contains(got, "read-only file system") {
		t.Fatalf("a read-only root: %s", got)
	}

	// The user is the image's.
	for _, tc := range [][2]string{{"app", "1000 1000 [50]"}, {"app:app", "1000 1000 []"}, {"1000:50", "1000 50 []"}, {"", "0 0 []"}} {
		if got := run("--user", tc[0], tag, "/probe", "id"); got != tc[1]+"\n" {
			t.Errorf("user %q: %q", tc[0], got)
		}
	}
	var stderr bytes.Buffer
	if err := (Command{Stdout: io.Discard, Stderr: &stderr}).Run(t.Context(), []string{"run", "--rm", "--user", "nobody", tag, "/probe", "id"}); err == nil {
		t.Error("ran as a user that the image does not have")
	}

	// An empty volume gets the image's files, once, also when two
	// containers mount it at once, and also when it is read-only.
	files := []string{tag, "/probe", "files", "/var/site/.", "/var/site/index.html", "/var/site/same", "/var/site/locked", "/var/site/locked/file", "/var/site/abs", "/var/site/null"}
	filled := "/var/site/. 40750 33:33\n" +
		"/var/site/index.html 100644 33:33 \"hello\"\n" +
		"/var/site/same 100644 33:33 \"hello\"\n" +
		"/var/site/locked 40755 0:0\n" +
		"/var/site/locked/file 100444 0:0 \"fixed\"\n" +
		"/var/site/abs 120777 0:0 -> /etc/passwd\n" +
		"/var/site/null: no such file or directory\n"
	var outs [2]string
	for i := range outs {
		wg.Go(func() { outs[i] = run(append([]string{"-v", "site:/var/site"}, files...)...) })
	}
	wg.Wait()
	for _, got := range append(outs[:], run(append([]string{"-v", "readonly:/var/site:ro"}, files...)...)) {
		if got != filled {
			t.Fatalf("a filled volume has:\n%s\nnot:\n%s", got, filled)
		}
	}
	volume := filepath.Join(os.Getenv("TIMMY_HOME"), "volumes", "site")
	if err := os.WriteFile(filepath.Join(volume, "index.html"), []byte("mine"), 0644); err != nil {
		t.Fatal(err)
	}
	if got := run("-v", "site:/srv/www", tag, "/probe", "files", "/srv/www/index.html"); got != "/srv/www/index.html 100644 33:33 \"mine\"\n" {
		t.Fatalf("a volume with files was filled again: %s", got)
	}
	stderr.Reset()
	err = (Command{Stdout: io.Discard, Stderr: &stderr}).Run(t.Context(), []string{"run", "--rm", "-v", "loop:/loop/x", tag, "/probe", "id"})
	if err == nil || !strings.Contains(err.Error(), "too many symbolic links in /loop/x") {
		t.Fatalf("a volume at a loop: %v\n%s", err, &stderr)
	}
}
