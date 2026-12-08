package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// imageCLI runs commands against an empty store and the test registry. Each
// call returns what the command printed to stdout and to stderr.
func imageCLI(t *testing.T) (state string, run func(args ...string) (string, string, error)) {
	t.Helper()
	testRegistry(t)
	state = t.TempDir()
	t.Setenv("TIMMY_HOME", state)
	return state, func(args ...string) (string, string, error) {
		var stdout, stderr bytes.Buffer
		err := (Command{Stdout: &stdout, Stderr: &stderr}).Run(t.Context(), args)
		return stdout.String(), stderr.String(), err
	}
}

// testImage is an image for arch whose layers are the given ones.
func testImage(t *testing.T, arch string, layers ...v1.Layer) v1.Image {
	t.Helper()
	img, err := mutate.AppendLayers(empty.Image, layers...)
	if err == nil {
		img, err = mutate.ConfigFile(img, &v1.ConfigFile{OS: "linux", Architecture: arch, RootFS: v1.RootFS{Type: "layers"}})
	}
	if err == nil {
		// Setting the config drops the layers' diff IDs. Add them again.
		img, err = mutate.AppendLayers(img, layers...)
	}
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func mustDigest(t *testing.T, of interface{ Digest() (v1.Hash, error) }) v1.Hash {
	t.Helper()
	digest, err := of.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

func TestDeleteImages(t *testing.T) {
	state, run := imageCLI(t)
	must := func(args ...string) string {
		t.Helper()
		out, _, err := run(args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	layer := func() v1.Layer {
		t.Helper()
		l, err := random.Layer(512, "application/vnd.oci.image.layer.v1.tar+gzip")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	shared, onlyApp, onlyOther := layer(), layer(), layer()
	app, other := testImage(t, "arm64", shared, onlyApp), testImage(t, "arm64", shared, onlyOther)
	arm, _ := imagePlatform("linux/arm64")
	amd, _ := imagePlatform("linux/amd64")
	// The AMD64 variant is never pulled: its manifest is absent from the store.
	index := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: app, Descriptor: v1.Descriptor{Platform: &arm}},
		mutate.IndexAddendum{Add: testImage(t, "amd64", layer()), Descriptor: v1.Descriptor{Platform: &amd}})
	const appTag, otherTag = "registry.example.test/app:v1", "registry.example.test/other:v1"
	cmd := Command{Stdout: io.Discard, Stderr: io.Discard}
	if err := cmd.pushTags(t.Context(), index, mustDigest(t, index), []string{appTag}); err != nil {
		t.Fatal(err)
	}
	if err := cmd.pushTags(t.Context(), other, mustDigest(t, other), []string{otherTag}); err != nil {
		t.Fatal(err)
	}
	pull := func() {
		must("image", "pull", "--arch", "arm64", appTag)
		// It has arm64's alone, which is pulled for an amd64 host too.
		must("image", "pull", otherTag)
		must("image", "tag", appTag, "registry.example.test/app:v2")
		must("image", "tag", appTag, "elsewhere/app")
	}
	pull()
	id := mustDigest(t, index).Hex[:12]

	blob := func(h v1.Hash) string { return filepath.Join(state, "images", "blobs", h.Algorithm, h.Hex) }
	exists := func(path string) bool {
		_, err := os.Stat(path)
		return err == nil
	}
	// The files of each image's disk, as a run leaves them, and what an
	// older timmy flattened, what a run is still writing, and a blob that an
	// earlier build of a tag left behind.
	disk := func(img v1.Image, suffix string) string {
		return filepath.Join(state, "rootfs", mustDigest(t, img).Hex+suffix)
	}
	orphan := blob(v1.Hash{Algorithm: "sha256", Hex: strings.Repeat("0", 64)})
	writing := filepath.Join(state, "rootfs", ".timmy-writing")
	if err := os.MkdirAll(filepath.Dir(writing), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{disk(app, ".img"), disk(app, ".json"), disk(app, ".lock"), disk(app, ".tar"), disk(other, ".img"), disk(other, ".json"), orphan, writing} {
		if err := os.WriteFile(path, []byte("data"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	names := "elsewhere/app:latest\nregistry.example.test/app:v1\nregistry.example.test/app:v2\n" + otherTag + "\n"
	if got := must("image", "list", "--quiet"); got != names {
		t.Fatalf("image names: %q", got)
	}
	if got := strings.Fields(must("image", "ls")); len(got) != 15 || strings.Join(got[:6], " ") != "NAME TAG DIGEST elsewhere/app latest "+id {
		t.Fatalf("image table: %q", got)
	}
	if got := strings.Fields(must("i", "ls", "-v")); len(got) != 30 || strings.Join(got[3:10], " ") != "PLATFORM CREATED SIZE elsewhere/app latest "+id+" linux/arm64" || !strings.HasSuffix(got[11], "B") {
		t.Fatalf("verbose image table: %q", got)
	}
	var listed []imageInfo
	if err := json.Unmarshal([]byte(must("image", "list", "--format", "json")), &listed); err != nil || len(listed) != 4 ||
		listed[1].Reference != appTag || listed[1].Digest != mustDigest(t, index).String() || listed[1].Size == 0 ||
		!slices.Equal(listed[1].Platforms, []string{"linux/arm64"}) {
		t.Fatalf("image list as JSON: %+v, %v", listed, err)
	}

	// Removing one of several names keeps the image. Any removal also clears
	// what no image refers to.
	out, stderr, err := run("image", "delete", "registry.example.test/app:v2")
	if err != nil || out != "registry.example.test/app:v2\n" || !strings.Contains(stderr, "Reclaimed 4B") {
		t.Fatalf("delete a name: %q, %q, %v", out, stderr, err)
	}
	if exists(orphan) || !exists(blob(mustDigest(t, onlyApp))) || !exists(disk(app, ".img")) {
		t.Fatal("deleting a name removed the image, or kept an unused blob")
	}
	// One that is not found does not keep the others, and can be ignored.
	if _, _, err := run("image", "delete", "registry.example.test/app:missing"); !errors.Is(err, errNoImage) {
		t.Fatalf("delete a missing image: %v", err)
	}
	for _, args := range [][]string{{"image", "delete"}, {"image", "delete", "--all", appTag}, {"image", "list", "extra"}, {"image", "list", "--format", "yaml"}} {
		if _, _, err := run(args...); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	// By ID, all names of the image go.
	out, _, err = run("image", "rm", "--force", "registry.example.test/app:missing", id)
	if err != nil || out != "registry.example.test/app:v1\nelsewhere/app:latest\n" {
		t.Fatalf("delete by ID: %q, %v", out, err)
	}
	for path, kept := range map[string]bool{
		blob(mustDigest(t, index)): false, blob(mustDigest(t, app)): false, blob(mustDigest(t, onlyApp)): false,
		disk(app, ".img"): false, disk(app, ".json"): false, disk(app, ".lock"): false, disk(app, ".tar"): false, orphan: false,
		blob(mustDigest(t, shared)): true, blob(mustDigest(t, onlyOther)): true, blob(mustDigest(t, other)): true,
		disk(other, ".img"): true, disk(other, ".json"): true, writing: true,
	} {
		if exists(path) != kept {
			t.Errorf("%s: kept %v, want %v", path, !kept, kept)
		}
	}
	// The image that shared a layer still has all of it.
	o, err := parseRun([]string{"--pull=never", otherTag}, io.Discard, "test")
	if err != nil {
		t.Fatal(err)
	}
	img, err := cmd.resolveRunImage(t.Context(), state, o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := streamRootfs(io.Discard, img); err != nil {
		t.Fatalf("image that shared a layer: %v", err)
	}
	if _, _, err := run("image", "tag", appTag, "again"); !errors.Is(err, errNoImage) {
		t.Fatalf("tag a removed image: %v", err)
	}
	if got := must("image", "delete", "registry.example.test/other@"+mustDigest(t, other).String()); got != otherTag+"\n" {
		t.Fatalf("delete by digest: %q", got)
	}
	empty := func() bool {
		left, _ := filepath.Glob(filepath.Join(state, "images", "blobs", "*", "*"))
		return len(left) == 0 && must("image", "list", "-q") == ""
	}
	if !empty() || exists(disk(other, ".img")) || exists(disk(other, ".json")) {
		t.Fatal("the store is not empty")
	}
	pull()
	if got := must("image", "delete", "--all"); len(strings.Fields(got)) != 4 || !empty() {
		t.Fatalf("delete all: %q", got)
	}
}

func TestPlatformOptions(t *testing.T) {
	_, run := imageCLI(t)
	must := func(args ...string) string {
		t.Helper()
		out, _, err := run(args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	arm, _ := imagePlatform("linux/arm64")
	amd, _ := imagePlatform("linux/amd64")
	index := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: testImage(t, "arm64"), Descriptor: v1.Descriptor{Platform: &arm}},
		mutate.IndexAddendum{Add: testImage(t, "amd64"), Descriptor: v1.Descriptor{Platform: &amd}})
	cmd := Command{Stdout: io.Discard, Stderr: io.Discard}
	const source, copy = "registry.example.test/tools:v1", "registry.example.test/copy:v1"
	if err := cmd.pushTags(t.Context(), index, mustDigest(t, index), []string{source}); err != nil {
		t.Fatal(err)
	}
	remoteImage := func() *remote.Descriptor {
		t.Helper()
		pushed, err := remote.Get(name.MustParseReference(copy), remote.WithAuthFromKeychain(authn.DefaultKeychain))
		if err != nil {
			t.Fatal(err)
		}
		return pushed
	}
	// By default the host's platform.
	out, stderr, err := run("image", "pull", source)
	if err != nil || out != "" || stderr != "Pulling "+source+" for "+hostPlatform().String()+"\n" {
		t.Fatalf("pull: %q, %q, %v", out, stderr, err)
	}
	must("image", "tag", source, copy)
	// The other platform has to be here to be pushed.
	other := otherPlatform(hostPlatform())
	for _, args := range [][]string{{"image", "push", "--arch", other.Architecture, copy}, {"image", "pull", "--platform", "linux/s390x", source}, {"image", "pull", "-a", "riscv64", source}} {
		if _, _, err := run(args...); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
	digest := mustDigest(t, testImage(t, other.Architecture)).String()
	must("image", "pull", "-a", other.Architecture, source)
	if got := must("image", "push", "--platform", other.String(), copy); got != "registry.example.test/copy@"+digest+"\n" {
		t.Fatalf("push one platform: %q", got)
	}
	if pushed := remoteImage(); !pushed.MediaType.IsImage() || pushed.Digest.String() != digest {
		t.Fatalf("pushed platform: %v", pushed.Descriptor)
	}
	must("image", "push", copy)
	if pushed := remoteImage(); pushed.Digest != mustDigest(t, index) {
		t.Fatalf("pushed image: %v", pushed.Descriptor)
	}
	var listed []imageInfo
	if err := json.Unmarshal([]byte(must("image", "list", "--format", "json")), &listed); err != nil || len(listed) != 2 ||
		!slices.Equal(listed[0].Platforms, []string{"linux/arm64", "linux/amd64"}) {
		t.Fatalf("platforms of an image: %+v, %v", listed, err)
	}

	for args, want := range map[string]string{"-a amd64 app": "amd64", "--arch arm64 app": "arm64", "--platform linux/amd64 -a arm64 app": "amd64", "--cwd /srv app": hostPlatform().Architecture} {
		o, err := parseRun(strings.Fields(args), io.Discard, "test")
		if err != nil || o.platform.Architecture != want || (strings.Contains(args, "cwd") && o.workdir != "/srv") {
			t.Errorf("run %s: %+v, %v", args, o, err)
		}
	}
	// A build takes the current directory, and a Containerfile in it.
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Containerfile"), []byte("FROM scratch"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	b, err := parseBuild([]string{"-a", "amd64", "--arch", "arm64"}, nil, io.Discard, "test")
	if resolved, _ := filepath.EvalSymlinks(dir); err != nil || b.ContextDir != resolved && b.ContextDir != dir ||
		string(b.Dockerfile) != "FROM scratch" || !slices.Contains(b.Build, "platform=linux/amd64,linux/arm64") {
		t.Fatalf("build defaults: %+v, %v", b, err)
	}
}
