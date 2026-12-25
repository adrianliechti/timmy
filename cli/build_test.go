package cli

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func TestBuildOptions(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MESSAGE", "value with spaces")
	b, err := parseBuild([]string{dir, "-f-", "-t", "myimage", "-t", "example.org/team/myimage:v2",
		"--build-arg", "MESSAGE", "--build-arg=A=x,y", "--target", "app", "--push", "--platform", `"linux/amd64",linux/arm64`, "--no-host-certificates"},
		strings.NewReader("FROM scratch"), io.Discard, "timmy")
	if err != nil {
		t.Fatal(err)
	}
	if string(b.Dockerfile) != "FROM scratch" || b.ContextDir != dir || !b.push || !b.NoHostCertificates ||
		!slices.Equal(b.tags, []string{"docker.io/library/myimage:latest", "example.org/team/myimage:v2"}) ||
		!slices.Contains(b.Build, "build-arg:MESSAGE=value with spaces") || !slices.Contains(b.Build, "build-arg:A=x,y") ||
		!slices.Contains(b.Build, "platform=linux/amd64,linux/arm64") {
		t.Fatalf("unexpected build: %+v", b)
	}
	if _, err := parseBuild([]string{"--builder", "roomette", dir}, nil, io.Discard, "timmy"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"--push", dir}, {"--builder", "external-worker", dir}, {"--platform", "windows/amd64", dir}, {"-t", "bad tag", dir}, {"-o", "type=oci", dir}} {
		if _, err := parseBuild(args, nil, io.Discard, "timmy"); err == nil {
			t.Errorf("accepted invalid build options %v", args)
		}
	}
}

// Exercise the registry's HTTP protocol, including authentication, without a
// network listener or access to any of the developer's registry credentials.
type registryTransport struct{ handler http.Handler }

func (r registryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body == nil {
		req.Body = http.NoBody
	}
	rec := httptest.NewRecorder()
	r.handler.ServeHTTP(rec, req)
	if req.Body != nil {
		req.Body.Close()
	}
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

func testRegistry(t *testing.T) {
	t.Helper()
	config := t.TempDir()
	t.Setenv("DOCKER_CONFIG", config)
	encoded := base64.StdEncoding.EncodeToString([]byte("test:password"))
	if err := os.WriteFile(filepath.Join(config, "config.json"),
		[]byte(`{"auths":{"registry.example.test":{"auth":"`+encoded+`"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	handler := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	old := remote.DefaultTransport
	remote.DefaultTransport = registryTransport{http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		user, pass, _ := req.BasicAuth()
		if user != "test" || pass != "password" {
			w.Header().Set("WWW-Authenticate", `Basic realm="test registry"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, req)
	})}
	t.Cleanup(func() { remote.DefaultTransport = old })
}

func TestPushArchive(t *testing.T) {
	testRegistry(t)
	img, err := random.Image(1024, 1)
	if err != nil {
		t.Fatal(err)
	}
	tag := name.MustParseReference("registry.example.test/demo:v1").(name.Tag)
	file := filepath.Join(t.TempDir(), "image.tar")
	if err := tarball.WriteToFile(file, tag, img); err != nil {
		t.Fatal(err)
	}
	tags := []string{tag.Name(), "registry.example.test/demo:v2"}
	if err := (Command{Stdout: io.Discard, Stderr: io.Discard}).pushArchive(context.Background(), file, tags); err != nil {
		t.Fatal(err)
	}
	want, err := img.ConfigName()
	if err != nil {
		t.Fatal(err)
	}
	for _, tag := range tags {
		ref, err := name.NewTag(tag)
		if err != nil {
			t.Fatal(err)
		}
		got, err := remote.Image(ref, remote.WithAuthFromKeychain(authn.DefaultKeychain))
		if err != nil {
			t.Fatal(err)
		}
		if digest, err := got.ConfigName(); err != nil || digest != want {
			t.Fatalf("%s: got %v (%v), want %v", tag, digest, err, want)
		}
	}
}

func TestGuestBuildAndPush(t *testing.T) {
	if os.Getenv("TIMMY_TEST_GUEST") != "1" {
		t.Skip("set TIMMY_TEST_GUEST=1 to boot Roomette")
	}
	testRegistry(t)
	if os.Getenv("TIMMY_HOME") == "" {
		t.Setenv("TIMMY_HOME", t.TempDir())
	}
	dir := t.TempDir()
	// A native executable and a nested execve distinguish real execution of
	// both architectures from simply emitting two platform descriptors.
	source := filepath.Join("testdata", "guest-probe.go")
	for _, arch := range []string{"amd64", "arm64"} {
		cmd := exec.CommandContext(t.Context(), "go", "build", "-ldflags=-s -w", "-o", filepath.Join(dir, "probe-"+arch), source)
		cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("build %s probe: %s (%v)", arch, output, err)
		}
	}
	dockerfile := `FROM scratch
ARG TARGETARCH
COPY --chmod=0755 probe-${TARGETARCH} /probe
RUN --mount=type=cache,target=/cache ["/probe"]
RUN ["/probe", "resources", "/resources"]
`
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0600); err != nil {
		t.Fatal(err)
	}
	// Build and publish with only the Go executable available to the host.
	t.Setenv("PATH", t.TempDir())
	const tag = "registry.example.test/guest-smoke:v1"
	archive := filepath.Join(t.TempDir(), "guest.tar")
	if err := (Command{}).Run(t.Context(), []string{"build", "--platform", "linux/amd64,linux/arm64", "--no-cache", "--push", "-t", tag, "-t", "registry.example.test/guest-smoke:latest", "-o", "type=oci,dest=" + archive, dir}); err != nil {
		t.Fatal(err)
	}
	// A subsequent push must find the same saved index.
	if err := (Command{}).Run(t.Context(), []string{"image", "push", tag}); err != nil {
		t.Fatal(err)
	}
	index, err := remote.Index(name.MustParseReference(tag), remote.WithAuthFromKeychain(authn.DefaultKeychain))
	if err != nil {
		t.Fatal(err)
	}
	digest, err := index.Digest()
	if err != nil {
		t.Fatal(err)
	}
	if err := checkArchiveIndex(archive, digest); err != nil {
		t.Fatal(err)
	}
	manifest, err := index.IndexManifest()
	if err != nil {
		t.Fatal(err)
	}
	var platforms []string
	for _, d := range manifest.Manifests {
		image, err := index.Image(d.Digest)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := image.ConfigFile()
		if err != nil {
			t.Fatal(err)
		}
		if d.Platform == nil || d.Platform.OS != "linux" || d.Platform.Architecture != cfg.Architecture {
			t.Fatalf("bad platform descriptor %+v", d)
		}
		files := mutate.Extract(image)
		r := tar.NewReader(files)
		found := map[string]string{}
		for len(found) < 2 {
			entry, err := r.Next()
			if err != nil {
				files.Close()
				t.Fatalf("looking for /verified and /resources in %s: %v", cfg.Architecture, err)
			}
			if name := strings.TrimPrefix(entry.Name, "./"); name == "verified" || name == "resources" {
				value, err := io.ReadAll(r)
				if err != nil {
					t.Fatal(err)
				}
				found[name] = string(value)
			}
		}
		files.Close()
		if found["verified"] != cfg.Architecture {
			t.Fatalf("expected %s execution, got %q", cfg.Architecture, found["verified"])
		}
		// The builder has buildSize by default.
		if cpus, kB, err := sizeOf(found["resources"]); err != nil || !hasSize(cpus, kB, buildSize()) {
			t.Fatalf("builder of %s: %q (%v)", cfg.Architecture, found["resources"], err)
		}
		platforms = append(platforms, cfg.Architecture)
	}
	t.Run("run", func(t *testing.T) { testGuestRun(t, tag) })
	t.Run("resources", func(t *testing.T) { testGuestResources(t, tag) })
	t.Run("stdio", func(t *testing.T) { testGuestStdio(t, tag) })
	t.Run("publish-ports", func(t *testing.T) { testGuestPublish(t, tag) })
	t.Run("localhost", func(t *testing.T) { testGuestLocalhost(t, tag) })
	t.Run("compose", func(t *testing.T) { testGuestCompose(t, tag) })
	t.Run("daemon", func(t *testing.T) { testGuestDaemon(t, tag) })
	slices.Sort(platforms)
	if !slices.Equal(platforms, []string{"amd64", "arm64"}) {
		t.Fatalf("wrong platforms: %v", platforms)
	}
}

func checkArchiveIndex(path string, digest v1.Hash) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	r := tar.NewReader(f)
	for {
		header, err := r.Next()
		if err != nil {
			return fmt.Errorf("looking for OCI archive index: %w", err)
		}
		if header.Name != "index.json" {
			continue
		}
		var index v1.IndexManifest
		if err = json.NewDecoder(r).Decode(&index); err != nil {
			return err
		}
		if len(index.Manifests) != 2 {
			return fmt.Errorf("expected both tags in the archive, got %d", len(index.Manifests))
		}
		for _, desc := range index.Manifests {
			if desc.Digest != digest {
				return fmt.Errorf("archive digest %s differs from published digest %s", desc.Digest, digest)
			}
		}
		return nil
	}
}

func TestGuestContextIgnore(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"Dockerfile":    "FROM scratch",
		".dockerignore": "*.bin\n",
		"ignored.bin":   "private",
		"keep.bin":      "included by negation",
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	rules := []byte("*.bin\n!keep.bin\nDockerfile\n")
	var archive bytes.Buffer
	if err := writeContext(t.Context(), job{ContextDir: dir, Ignore: &rules}, &archive, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	var names []string
	r := tar.NewReader(&archive)
	for {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	if !slices.Equal(names, []string{".dockerignore", "Dockerfile", "keep.bin"}) {
		t.Fatalf("guest context tar contains %v", names)
	}
}
