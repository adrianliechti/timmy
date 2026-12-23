package cli

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/roomette"
	"github.com/adrianliechti/timmy/internal/share"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

func TestVolumeCommands(t *testing.T) {
	// Not there yet, as on a new machine.
	state := filepath.Join(t.TempDir(), "home")
	t.Setenv("TIMMY_HOME", state)
	run := func(args ...string) (string, string, error) {
		var stdout, stderr bytes.Buffer
		err := (Command{Stdout: &stdout, Stderr: &stderr}).Run(t.Context(), args)
		return stdout.String(), stderr.String(), err
	}
	must := func(args ...string) string {
		t.Helper()
		out, _, err := run(args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	if out := must("volume", "list", "-q"); out != "" {
		t.Fatalf("volumes before any was made: %q", out)
	}
	if _, _, err := run("volume", "rm", "typo"); !errors.Is(err, errNoVolume) {
		t.Fatalf("delete a missing volume: %v", err)
	}
	if _, err := os.Stat(filepath.Join(state, "volumes", ".locks", "typo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a missing volume got a lock file: %v", err)
	}
	if info, err := os.Stat(state); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0700) {
		t.Fatalf("state directory: %v, %v", info.Mode(), err)
	}
	for _, name := range []string{"data", "cache", "app_db"} {
		if out := must("volume", "create", name); out != name+"\n" {
			t.Fatalf("create %s: %q", name, out)
		}
	}
	dir := filepath.Join(state, "volumes")
	if err := os.WriteFile(filepath.Join(dir, "data", "file"), []byte("12345"), 0600); err != nil {
		t.Fatal(err)
	}
	// What a container left: a directory that its owner may not change.
	locked := filepath.Join(dir, "cache", "locked")
	if err := os.Mkdir(locked, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "file"), []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0700) })

	if out := must("volume", "ls", "--quiet"); out != "app_db\ncache\ndata\n" {
		t.Fatalf("volume names: %q", out)
	}
	if got := strings.Fields(must("v", "ls")); strings.Join(got, " ") != "NAME SIZE app_db 0B cache 3B data 5B" {
		t.Fatalf("volume table: %q", got)
	}
	var listed []volumeInfo
	if err := json.Unmarshal([]byte(must("volume", "list", "--format", "json")), &listed); err != nil || len(listed) != 3 ||
		listed[2] != (volumeInfo{Name: "data", Source: filepath.Join(dir, "data"), Size: 5}) {
		t.Fatalf("volumes as JSON: %+v, %v", listed, err)
	}
	// Inspect prints what it finds, and fails for the rest.
	out, _, err := run("volume", "inspect", "data", "missing")
	var inspected []volumeInfo
	if !errors.Is(err, errNoVolume) || json.Unmarshal([]byte(out), &inspected) != nil || len(inspected) != 1 || inspected[0].Size != 5 {
		t.Fatalf("inspect: %q, %v", out, err)
	}
	for _, args := range [][]string{
		{"volume", "create", "data"}, {"volume", "create", "../escape"}, {"volume", "create"},
		{"volume", "delete"}, {"volume", "delete", "--all", "data"}, {"volume", "rm", "missing"},
		{"volume", "list", "--format", "yaml"}, {"volume", "prune", "data"}, {"volume", "unknown"},
	} {
		if _, _, err := run(args...); err == nil {
			t.Errorf("accepted %v", args)
		}
	}

	// A running container keeps its volume: delete fails and prune passes it over.
	inUse, err := useVolume(t.Context(), dir, "data")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := run("volume", "delete", "data"); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("deleted a volume in use: %v", err)
	}
	out, stderr, err := run("volume", "prune")
	if err != nil || out != "app_db\ncache\n" || !strings.Contains(stderr, "Reclaimed 3B") {
		t.Fatalf("prune: %q, %q, %v", out, stderr, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "cache")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("pruned volume is still there: %v", err)
	}
	inUse.Close()
	out, stderr, err = run("volume", "rm", "--all")
	if err != nil || out != "data\n" || !strings.Contains(stderr, "Reclaimed 5B") {
		t.Fatalf("delete all: %q, %q, %v", out, stderr, err)
	}
	if out := must("volume", "list", "-q"); out != "" {
		t.Fatalf("volumes after deleting all: %q", out)
	}
}

func TestRunMountsAndHosts(t *testing.T) {
	bind := t.TempDir()
	o, err := parseRun([]string{
		"--hostname", "web.local", "--add-host", "db:10.0.0.2", "--add-host", "v6=[::1]", "--add-host", "host:host-gateway",
		"--tmpfs", "/tmp", "--tmpfs", "/run/cache:size=64m,exec",
		"--mount", "type=bind,source=" + bind + ",target=/src,readonly",
		"--mount", "type=volume,src=data,dst=/data",
		"--mount", "type=tmpfs,destination=/scratch,tmpfs-size=1m,tmpfs-mode=1770",
		"--read-only", "--init", "alpine", "sh",
	}, io.Discard, "timmy")
	if err != nil {
		t.Fatal(err)
	}
	if o.hostname != "web.local" || !slices.Equal(o.hosts, []string{roomette.GuestIP + " web.local", "10.0.0.2 db", "::1 v6", roomette.HostIP + " host"}) {
		t.Fatalf("hosts: %q %q", o.hostname, o.hosts)
	}
	if !slices.Equal(o.volumes, []volume{{source: bind, target: "/src", readonly: true}, {source: "data", target: "/data", named: true}}) {
		t.Fatalf("volumes: %+v", o.volumes)
	}
	spec, err := containerSpec(v1.Config{}, o, imageAccounts{})
	if err != nil {
		t.Fatal(err)
	}
	if !spec.Root.Readonly || spec.Hostname != "web.local" || !slices.Equal(spec.Process.Args, []string{initPath, "--", "sh"}) {
		t.Fatalf("spec: root %+v, hostname %q, args %q", spec.Root, spec.Hostname, spec.Process.Args)
	}
	mounts := map[string]specs.Mount{}
	for _, m := range spec.Mounts {
		mounts[m.Destination] = m
	}
	for target, options := range map[string]string{
		"/tmp":       "nosuid nodev noexec",
		"/run/cache": "nosuid nodev size=64m",
		"/scratch":   "nosuid nodev noexec size=1048576 mode=1770",
		initPath:     "bind ro nosuid nodev",
	} {
		if got := strings.Join(mounts[target].Options, " "); got != options {
			t.Errorf("mount %s has options %q, want %q", target, got, options)
		}
	}
	if mounts[initPath].Source != "/sbin/tini-static" || mounts["/tmp"].Type != "tmpfs" {
		t.Errorf("mounts: %+v", mounts)
	}
	// Without the flags, nothing changes.
	o, err = parseRun([]string{"alpine", "sh"}, io.Discard, "timmy")
	if err != nil {
		t.Fatal(err)
	}
	if spec, err = containerSpec(v1.Config{}, o, imageAccounts{}); err != nil || spec.Root.Readonly || spec.Hostname != "timmy" || spec.Process.Args[0] != "sh" {
		t.Fatalf("default spec: %+v, %v", spec, err)
	}
	if !slices.Equal(o.hosts, []string{roomette.GuestIP + " timmy"}) {
		t.Fatalf("hosts of a default run: %q", o.hosts)
	}
	// On a read-only root, the volumes of the image stay writable with their
	// files, unless the user mounts something there.
	image := v1.Config{Volumes: map[string]struct{}{"/var/lib/db": {}, "/data": {}, "relative": {}}}
	o, err = parseRun([]string{"--read-only", "-v", "mine:/data", "db", "serve"}, io.Discard, "timmy")
	if err != nil {
		t.Fatal(err)
	}
	if spec, err = containerSpec(image, o, imageAccounts{}); err != nil {
		t.Fatal(err)
	}
	var copies []string
	for _, m := range spec.Mounts {
		if m.Type == "tmpfs" && slices.Contains(m.Options, "tmpcopyup") {
			copies = append(copies, m.Destination+" "+strings.Join(m.Options, ","))
		}
	}
	if !slices.Equal(copies, []string{"/var/lib/db nosuid,nodev,tmpcopyup"}) {
		t.Fatalf("writable copies of the image's volumes: %q", copies)
	}
	// Init is never put where a mount of the user would hold it.
	for _, args := range [][]string{{"-v", "dev:/dev"}, {"--tmpfs", initPath}} {
		o, err := parseRun(append(append([]string{"--init"}, args...), "alpine", "sh"), io.Discard, "timmy")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := containerSpec(v1.Config{}, o, imageAccounts{}); err == nil {
			t.Errorf("init under %v", args)
		}
	}

	for _, args := range [][]string{
		{"--hostname", "bad name"}, {"--hostname", strings.Repeat("a", 65)},
		{"--add-host", "db"}, {"--add-host", "db:not-an-ip"}, {"--add-host", "bad name:1.2.3.4"},
		{"--tmpfs", "tmp"}, {"--tmpfs", "/"}, {"--tmpfs", "/tmp:size=1m,,exec"},
		{"--tmpfs", "/data", "-v", "data:/data"},
		{"--mount", "type=bind,target=/src"}, {"--mount", "type=bind,source=" + filepath.Join(bind, "missing") + ",target=/src"},
		{"--mount", "type=volume,target=/data"}, {"--mount", "type=volume,source=../x,target=/data"},
		{"--mount", "type=tmpfs,source=x,target=/tmp"}, {"--mount", "type=tmpfs,target=/tmp,tmpfs-mode=999"},
		{"--mount", "type=volume,source=data,target=/data,tmpfs-size=1m"}, {"--mount", "source=data"},
		{"--mount", "type=npipe,source=x,target=/x"}, {"--mount", "type=bind,source=" + bind + ",target=/src,bind-propagation=shared"},
		{"--mount", "type=bind,source=" + bind + ",target=/src,readonly=maybe"},
	} {
		if _, err := parseRun(append(args, "alpine"), io.Discard, "timmy"); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}

func TestImageInspect(t *testing.T) {
	_, run := imageCLI(t)
	layer, err := random.Layer(512, "application/vnd.oci.image.layer.v1.tar+gzip")
	if err != nil {
		t.Fatal(err)
	}
	arm, _ := imagePlatform("linux/arm64")
	amd, _ := imagePlatform("linux/amd64")
	app := testImage(t, "arm64", layer)
	// The AMD64 variant is never pulled, so the store has no manifest of it.
	index := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: app, Descriptor: v1.Descriptor{Platform: &arm}},
		mutate.IndexAddendum{Add: testImage(t, "amd64", layer), Descriptor: v1.Descriptor{Platform: &amd}})
	const tag = "registry.example.test/app:v1"
	if err := (Command{Stdout: io.Discard, Stderr: io.Discard}).pushTags(t.Context(), index, mustDigest(t, index), []string{tag}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := run("image", "pull", "--arch", "arm64", tag); err != nil {
		t.Fatal(err)
	}
	layerSize, err := layer.Size()
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{tag, mustDigest(t, index).Hex[:12]} {
		out, _, err := run("image", "inspect", ref, "registry.example.test/app:missing")
		var details []imageDetail
		if !errors.Is(err, errNoImage) || json.Unmarshal([]byte(out), &details) != nil || len(details) != 1 {
			t.Fatalf("inspect %s: %q, %v", ref, out, err)
		}
		d := details[0]
		if d.Reference != tag || d.Digest != mustDigest(t, index).String() || !d.MediaType.IsIndex() || len(d.Variants) != 1 {
			t.Fatalf("inspect %s: %+v", ref, d)
		}
		v := d.Variants[0]
		if v.Platform.Architecture != "arm64" || v.Digest != mustDigest(t, app).String() || v.Config == nil || v.Config.Architecture != "arm64" || v.Size <= layerSize {
			t.Fatalf("variant of %s: %+v", ref, v)
		}
	}
	if _, _, err := run("image", "inspect"); err == nil {
		t.Error("inspect without an image succeeded")
	}
}

func TestLogout(t *testing.T) {
	testRegistry(t)
	dir := os.Getenv("DOCKER_CONFIG")
	if _, err := loginWithInput(t, "password\n", "logout.example.test", "-u", "test", "--password-stdin"); err != nil {
		t.Fatal(err)
	}
	// Docker once saved logins under a URL.
	cf, err := loginConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	cf.AuthConfigs["https://logout.example.test"] = cf.AuthConfigs["logout.example.test"]
	if err := cf.Save(); err != nil {
		t.Fatal(err)
	}
	logout := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := (Command{Stdout: &out, Stderr: &out}).Run(t.Context(), append([]string{"registry", "logout"}, args...)); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if out := logout("logout.example.test"); out != "Removed login credentials for logout.example.test\n" {
		t.Fatalf("logout: %q", out)
	}
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil || strings.Contains(string(data), "logout.example.test") || !strings.Contains(string(data), "registry.example.test") {
		t.Fatalf("config after logout: %s, %v", data, err)
	}
	if out := logout("logout.example.test"); out != "Not logged in to logout.example.test\n" {
		t.Fatalf("second logout: %q", out)
	}
	if err := (Command{Stdout: io.Discard}).Run(t.Context(), []string{"registry", "logout", "a", "b"}); err == nil {
		t.Fatal("logout accepted two registries")
	}
	// A helper that is gone still lets the entry in config.json go.
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"credsStore":"timmy-missing","auths":{"gone.example.test":{}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err = (Command{Stdout: &stdout, Stderr: &stderr}).Run(t.Context(), []string{"registry", "logout", "gone.example.test"})
	data, _ = os.ReadFile(filepath.Join(dir, "config.json"))
	if err != nil || !strings.Contains(stdout.String(), "Removed") || !strings.Contains(stderr.String(), "Warning") || strings.Contains(string(data), "gone.example.test") {
		t.Fatalf("logout with a missing helper: %q, %q, %v, %s", &stdout, &stderr, err, data)
	}
	// Without an entry, the helper's error is what logout reports.
	if err := (Command{Stdout: io.Discard, Stderr: io.Discard}).Run(t.Context(), []string{"registry", "logout", "other.example.test"}); err == nil {
		t.Fatal("logout hid the error of a missing helper")
	}
}

// testArchive is a tar archive of the files that headers make. A regular
// file has its content in Linkname.
func testArchive(t *testing.T, headers ...tar.Header) []byte {
	t.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, h := range headers {
		body := ""
		if h.Typeflag == tar.TypeReg {
			body = h.Linkname
			h.Linkname, h.Size = "", int64(len(body))
		}
		if err := w.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// A volume gets the files of the directory that the guest sends, with their
// modes, times and owners. Its directories stay writable for their owner.
func TestFillVolume(t *testing.T) {
	when := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	// As GNU tar makes it of the directory /srv/www of the image.
	archive := testArchive(t,
		tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0750, Uid: 33, Gid: 33, ModTime: when},
		tar.Header{Name: "./index.html", Typeflag: tar.TypeReg, Mode: 0644, Uid: 33, Gid: 33, Linkname: "hello", ModTime: when},
		tar.Header{Name: "./locked/", Typeflag: tar.TypeDir, Mode: 0555, ModTime: when},
		tar.Header{Name: "./locked/file", Typeflag: tar.TypeReg, Mode: 0444, Linkname: "fixed", ModTime: when},
		tar.Header{Name: "./same", Typeflag: tar.TypeLink, Linkname: "./index.html"},
		tar.Header{Name: "./elsewhere", Typeflag: tar.TypeLink, Linkname: "./missing"},
		tar.Header{Name: "./abs", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
		tar.Header{Name: "./null", Typeflag: tar.TypeChar, Devmajor: 1, Devminor: 3},
	)
	dir := t.TempDir()
	fill := func(name, reply string) (map[string]string, error) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, name), 0755); err != nil {
			t.Fatal(err)
		}
		lock, err := claimVolumeFill(t.Context(), dir, name)
		if err != nil || lock == nil {
			return nil, err
		}
		defer lock.Close()
		owners := map[string]string{}
		var answer bytes.Buffer
		guest := struct {
			io.Reader
			io.Writer
		}{strings.NewReader(reply), &answer}
		err = receiveVolumeFill(guest, filepath.Join(dir, name), func(name string, uid, gid int) {
			owners[name] = fmt.Sprintf("%d:%d", uid, gid)
		}, nil)
		if err == nil && answer.String() != "OK\n" {
			t.Fatalf("answered %q", &answer)
		}
		return owners, err
	}
	owners, err := fill("site", "DIR\n"+string(archive))
	if err != nil {
		t.Fatal(err)
	}
	vol := filepath.Join(dir, "site")
	t.Cleanup(func() { os.Chmod(filepath.Join(vol, "locked"), 0700) })
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(vol, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	if read("index.html") != "hello" || read("locked/file") != "fixed" || read("same") != "hello" {
		t.Fatal("files of the image are missing")
	}
	// Windows itself cannot follow the LX links of an unprivileged user.
	s, err := share.Open(vol, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if link, err := s.FS.Readlink("abs"); err != nil || link != "/etc/passwd" {
		t.Fatalf("symlink: %q, %v", link, err)
	}
	for _, name := range []string{"elsewhere", "null"} {
		if _, err := os.Lstat(filepath.Join(vol, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was copied: %v", name, err)
		}
	}
	if runtime.GOOS != "windows" {
		for name, want := range map[string]fs.FileMode{".": 0750, "index.html": 0644, "locked": 0755, "locked/file": 0444} {
			info, err := os.Stat(filepath.Join(vol, name))
			if err != nil || info.Mode().Perm() != want {
				t.Errorf("mode of %s: %v, want %v (%v)", name, info.Mode().Perm(), want, err)
			}
		}
		if info, err := os.Stat(filepath.Join(vol, "index.html")); err != nil || !info.ModTime().Equal(when) {
			t.Errorf("time of index.html: %v", err)
		}
	}
	if fmt.Sprint(owners) != "map[.:33:33 index.html:33:33]" {
		t.Errorf("owners: %v", owners)
	}

	// A volume that has files keeps them as they are.
	if err := os.WriteFile(filepath.Join(vol, "index.html"), []byte("mine"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := fill("site", "DIR\n"+string(archive)); err != nil || read("index.html") != "mine" {
		t.Fatalf("refilled a volume with files: %v", err)
	}
	// The guest found nothing to fill it with, or why it could not.
	if _, err := fill("empty", "NONE\n"); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "empty")); len(entries) != 0 {
		t.Fatalf("filled the volume with %v", entries)
	}
	for _, reply := range []string{"ERROR too many symbolic links in /loop/x\n", "", "DIR\nnot an archive"} {
		if _, err := fill("empty", reply); err == nil {
			t.Errorf("filled from %q", reply)
		}
	}
}

func TestVolumeNoCopy(t *testing.T) {
	o, err := parseRun([]string{"-v", "a:/a:nocopy", "-v", "b:/b:ro,nocopy", "-v", "c:/c", "--mount", "type=volume,src=d,dst=/d,volume-nocopy", "alpine"}, io.Discard, "timmy")
	if err != nil {
		t.Fatal(err)
	}
	want := []volume{
		{source: "a", target: "/a", named: true, nocopy: true},
		{source: "b", target: "/b", named: true, readonly: true, nocopy: true},
		{source: "c", target: "/c", named: true},
		{source: "d", target: "/d", named: true, nocopy: true},
	}
	if !slices.Equal(o.volumes, want) {
		t.Fatalf("volumes: %+v", o.volumes)
	}
	for _, args := range [][]string{{"-v", "a:/a:copy"}, {"-v", "a:/a:ro,"}, {"--mount", "type=bind,src=.,dst=/x,volume-nocopy"}} {
		if _, err := parseRun(append(args, "alpine"), io.Discard, "timmy"); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}
