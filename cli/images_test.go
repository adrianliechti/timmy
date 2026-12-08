package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func TestImageCommands(t *testing.T) {
	testRegistry(t)
	ctx := t.Context()
	state := t.TempDir()
	t.Setenv("TIMMY_HOME", state)
	const source = "registry.example.test/tools:v1"
	const dest = "registry.example.test/tools:copy"
	var stdout, stderr bytes.Buffer
	cmd := Command{Stdout: &stdout, Stderr: &stderr}
	run := func(args ...string) string {
		t.Helper()
		stdout.Reset()
		if err := cmd.Run(ctx, args); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return stdout.String()
	}
	imgs := map[string]v1.Image{}
	var adds []mutate.IndexAddendum
	for _, arch := range []string{"arm64", "amd64"} {
		platform, _ := imagePlatform("linux/" + arch)
		img, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: arch, Config: v1.Config{Cmd: []string{"/hello"}}})
		if err != nil {
			t.Fatal(err)
		}
		imgs[arch] = img
		adds = append(adds, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{Platform: &platform}})
	}
	index := mutate.AppendManifests(empty.Index, adds...)
	digest, err := index.Digest()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.pushTags(ctx, index, digest, []string{source}); err != nil {
		t.Fatal(err)
	}
	resolve := func(policy, arch, ref string) (v1.Hash, error) {
		t.Helper()
		o, err := parseRun([]string{"--pull=" + policy, "--platform", "linux/" + arch, ref}, io.Discard, "test")
		if err != nil {
			t.Fatal(err)
		}
		img, err := cmd.resolveRunImage(ctx, state, o)
		if err != nil {
			return v1.Hash{}, err
		}
		return img.Digest()
	}
	online := remote.DefaultTransport
	offline := registryTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected registry request %s", r.URL)
		w.WriteHeader(http.StatusServiceUnavailable)
	})}
	remote.DefaultTransport = offline
	if _, err := resolve("never", "arm64", source); !errors.Is(err, errNoImage) {
		t.Fatal(err)
	}
	remote.DefaultTransport = online
	run("image", "pull", "--arch", "arm64", source)
	run("image", "tag", source, dest)
	if result := run("image", "list", "-q"); result != dest+"\n"+source+"\n" {
		t.Fatalf("image list: %q", result)
	}
	run("image", "push", dest)
	// Pushing just the cached ARM64 variant must succeed on its own.
	out, err := remote.Get(name.MustParseReference(dest), remote.WithAuthFromKeychain(authn.DefaultKeychain))
	if err != nil || !out.MediaType.IsImage() {
		t.Fatalf("single-platform push: %v", err)
	}
	if _, err := resolve("missing", "amd64", source); err != nil {
		t.Fatal(err)
	}
	remote.DefaultTransport = offline
	for _, arch := range []string{"arm64", "amd64"} {
		got, err := resolve("missing", arch, source)
		want, _ := imgs[arch].Digest()
		if err != nil || got != want {
			t.Fatalf("%s = %s (%v), want %s", arch, got, err, want)
		}
	}
	run("image", "tag", digest.Hex[:12], "offline:v2")
	archive := filepath.Join(t.TempDir(), "archive.tar")
	run("image", "save", "-o", archive, source, "offline:v2")
	state = t.TempDir()
	t.Setenv("TIMMY_HOME", state)
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd.Stdin = f
	run("image", "load")
	pin := strings.Split(source, ":")[0] + "@" + digest.String()
	for _, ref := range []string{source, "offline:v2", pin} {
		for _, arch := range []string{"arm64", "amd64"} {
			got, err := resolve("never", arch, ref)
			want, _ := imgs[arch].Digest()
			if err != nil || got != want {
				t.Fatalf("%s %s: %s (%v)", ref, arch, got, err)
			}
		}
	}
	remote.DefaultTransport = online
	arm := imgs["arm64"]
	want, _ := arm.Digest()
	if err := cmd.pushTags(ctx, arm, want, []string{source}); err != nil {
		t.Fatal(err)
	}
	if got, err := resolve("always", "arm64", source); err != nil || got != want {
		t.Fatal(got, err)
	}
	if _, err := resolve("never", "amd64", source); !errors.Is(err, errPlatform) {
		t.Fatalf("stale variant after refresh: %v", err)
	}
	// A failed refresh leaves the previous tag available.
	if _, err := resolve("always", "amd64", source); !errors.Is(err, errPlatform) {
		t.Fatal(err)
	}
	if got, err := resolve("never", "arm64", source); err != nil || got != want {
		t.Fatal(got, err)
	}
}

// A run, a pull and a service default to the host's platform. An image
// that has none for it runs, and is pulled, for the other, unless the
// platform was asked for.
func TestDefaultPlatform(t *testing.T) {
	_, run := imageCLI(t)
	host, other := hostPlatform(), otherPlatform(hostPlatform())
	both := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: testImage(t, other.Architecture), Descriptor: v1.Descriptor{Platform: &other}},
		mutate.IndexAddendum{Add: testImage(t, host.Architecture), Descriptor: v1.Descriptor{Platform: &host}})
	alone := testImage(t, other.Architecture)
	const bothTag, aloneTag = "registry.example.test/both:v1", "registry.example.test/alone:v1"
	cmd := Command{Stdout: io.Discard, Stderr: io.Discard}
	if err := cmd.pushTags(t.Context(), both, mustDigest(t, both), []string{bothTag}); err != nil {
		t.Fatal(err)
	}
	if err := cmd.pushTags(t.Context(), alone, mustDigest(t, alone), []string{aloneTag}); err != nil {
		t.Fatal(err)
	}
	for args, want := range map[string]string{"app": host.Architecture, "--arch " + other.Architecture + " app": other.Architecture} {
		if o, err := parseRun(strings.Fields(args), io.Discard, "test"); err != nil || o.platform.Architecture != want || o.eitherPlatform != (args == "app") {
			t.Errorf("run %s: %+v, %v", args, o, err)
		}
	}
	if b, err := parseBuild([]string{t.TempDir()}, nil, io.Discard, "test"); err != nil || !slices.Contains(b.Build, "platform="+host.String()) {
		t.Errorf("build: %v, %v", b.Build, err)
	}
	_, stderr, err := run("image", "pull", aloneTag)
	if want := "Pulling " + aloneTag + " for " + other.String() + "\n" + aloneTag + " has no " + host.String() + " variant, pulled " + other.String() + "\n"; err != nil || stderr != want {
		t.Fatalf("pull of an image for the other platform: %q, %v", stderr, err)
	}
	if _, _, err := run("image", "pull", "--platform", host.String(), aloneTag); !errors.Is(err, errPlatform) {
		t.Fatalf("pull of a platform that the image does not have: %v", err)
	}
	if _, stderr, err := run("image", "pull", bothTag); err != nil || stderr != "Pulling "+bothTag+" for "+host.String()+"\n" {
		t.Fatalf("pull: %q, %v", stderr, err)
	}
	resolve := func(args ...string) (string, error) {
		t.Helper()
		o, err := parseRun(args, io.Discard, "test")
		if err != nil {
			t.Fatal(err)
		}
		img, err := cmd.resolveRunImage(t.Context(), os.Getenv("TIMMY_HOME"), o)
		if err != nil {
			return "", err
		}
		config, err := img.ConfigFile()
		return config.Architecture, err
	}
	asked := 0
	offline := registryTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked++
		w.WriteHeader(http.StatusForbidden)
	})}
	online := remote.DefaultTransport
	remote.DefaultTransport = offline
	defer func() { remote.DefaultTransport = online }()
	// An image that has none for the host's platform runs the other's from
	// the store, without asking the registry, unless the platform is asked for.
	if arch, err := resolve(aloneTag); err != nil || arch != other.Architecture || asked != 0 {
		t.Fatalf("run of an image for the other platform: %s, %v, %d requests", arch, err, asked)
	}
	if _, err := resolve("--platform", host.String(), "--pull", "never", aloneTag); !errors.Is(err, errPlatform) {
		t.Fatalf("run of a platform that the image does not have: %v", err)
	}
	// One that has the host's in the registry is pulled for it, but for
	// a run that may not pull.
	remote.DefaultTransport = online
	if _, _, err := run("image", "delete", bothTag); err != nil {
		t.Fatal(err)
	}
	run("image", "pull", "--platform", other.String(), bothTag)
	remote.DefaultTransport = offline
	if arch, err := resolve("--pull", "never", bothTag); err != nil || arch != other.Architecture {
		t.Fatalf("run of the other platform's that is here: %s, %v", arch, err)
	}
	if _, err := resolve(bothTag); err == nil || asked == 0 {
		t.Fatalf("run of an image whose host platform is not here did not ask the registry: %v", err)
	}
	remote.DefaultTransport = online
	if arch, err := resolve(bothTag); err != nil || arch != host.Architecture {
		t.Fatalf("run of an image for both: %s, %v", arch, err)
	}
}

func TestDockerArchiveAndRejectedLoad(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TIMMY_HOME", dir)
	cmd := Command{Stdout: io.Discard, Stderr: io.Discard}
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	img, err := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: "arm64"})
	if err != nil {
		t.Fatal(err)
	}
	if err := tarball.MultiWrite(map[name.Tag]v1.Image{name.MustParseReference("demo:a").(name.Tag): img, name.MustParseReference("demo:b").(name.Tag): img}, gz); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "images.tgz")
	if err := os.WriteFile(file, archive.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Run(t.Context(), []string{"image", "load", "-i", file}); err != nil {
		t.Fatal(err)
	}
	idx, err := layout.ImageIndexFromPath(filepath.Join(dir, "images"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := idx.IndexManifest()
	if err != nil || len(m.Manifests) != 2 {
		t.Fatal(m, err)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Run(t.Context(), []string{"image", "save", "demo"}); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(out.Bytes()))
	var bad bytes.Buffer
	tw := tar.NewWriter(&bad)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(h.Name, "blobs/") && len(data) > 0 {
			data[0] ^= 1
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, bad.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Run(t.Context(), []string{"image", "load", "-i", file}); err == nil {
		t.Fatal("accepted corrupt archive")
	}
	after, err := layout.ImageIndexFromPath(filepath.Join(dir, "images"))
	if err != nil {
		t.Fatal(err)
	}
	got, _ := after.Digest()
	want, _ := idx.Digest()
	if got != want {
		t.Fatal("failed load modified the catalog")
	}
}

func TestRunProcessOverrides(t *testing.T) {
	config := v1.Config{Entrypoint: []string{"/app"}, Cmd: []string{"start"}, WorkingDir: "/image"}
	for _, tc := range []struct {
		args, want []string
		cwd        string
	}{
		{[]string{"demo"}, []string{"/app", "start"}, "/image"},
		{[]string{"--entrypoint", "/bin/sh", "demo"}, []string{"/bin/sh"}, "/image"},
		{[]string{"--entrypoint=", "-w", "/new dir", "demo", "/bin/ls"}, []string{"/bin/ls"}, "/new dir"},
	} {
		o, err := parseRun(tc.args, io.Discard, "test")
		if err != nil {
			t.Fatal(err)
		}
		spec, err := containerSpec(config, o, imageAccounts{})
		if err != nil || !slices.Equal(spec.Process.Args, tc.want) || spec.Process.Cwd != tc.cwd {
			t.Fatal(tc, spec, err)
		}
	}
	for _, args := range [][]string{{"-w", "relative", "demo"}, {"--pull=sometimes", "demo"}} {
		if _, err := parseRun(args, io.Discard, "test"); err == nil {
			t.Fatalf("accepted %q", args)
		}
	}
}

func TestLoadUntaggedDockerArchives(t *testing.T) {
	var manifest tarball.Manifest
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	write := func(name string, data []byte) {
		t.Helper()
		if err := tw.WriteHeader(&tar.Header{Name: name, Size: int64(len(data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	for _, arch := range []string{"amd64", "arm64"} {
		file := arch + ".json"
		config, err := json.Marshal(v1.ConfigFile{OS: "linux", Architecture: arch})
		if err != nil {
			t.Fatal(err)
		}
		write(file, config)
		manifest = append(manifest, tarball.Descriptor{Config: file})
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	write("manifest.json", data)
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	input := filepath.Join(t.TempDir(), "archive.tar")
	if err := os.WriteFile(input, archive.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	t.Setenv("TIMMY_HOME", state)
	cmd := Command{Stdout: io.Discard, Stderr: io.Discard}
	if err := cmd.Run(t.Context(), []string{"image", "load", "-i", input}); err != nil {
		t.Fatal(err)
	}
	idx, err := openStore(filepath.Join(state, "images"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := idx.IndexManifest()
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Manifests) != 2 || m.Manifests[0].Digest == m.Manifests[1].Digest {
		t.Fatalf("loaded %v", m.Manifests)
	}
}
