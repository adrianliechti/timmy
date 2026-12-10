package cli

import (
	"encoding/base64"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/random"
)

func TestMirrorRewrite(t *testing.T) {
	t.Setenv("TIMMY_HOME", t.TempDir())
	t.Setenv("TIMMY_MIRRORS", "docker.io=artifacts.example.com/dockerhub, postgres=registry.example.org/library/postgres,ghcr.io/org=localhost:5000/mirror")
	mirrors, err := loadMirrors()
	if err != nil {
		t.Fatal(err)
	}
	digest := "sha256:ce977ae6d65918d0b58a5f8b5e940429c2ce42fa3a5619ec2bbc60b949c0ac95"
	for _, tc := range []struct{ image, want string }{
		{"postgres:16", "registry.example.org/library/postgres:16"},
		{"docker.io/library/postgres:16", "registry.example.org/library/postgres:16"},
		{"postgres-extra:1", "artifacts.example.com/dockerhub/library/postgres-extra:1"},
		{"alpine", "artifacts.example.com/dockerhub/library/alpine"},
		{"index.docker.io/bitnami/redis:7", "artifacts.example.com/dockerhub/bitnami/redis:7"},
		{"docker.io/kindest/node@" + digest, "artifacts.example.com/dockerhub/kindest/node@" + digest},
		{"docker.io/kindest/node:v1@" + digest, "artifacts.example.com/dockerhub/kindest/node:v1@" + digest},
		{"ghcr.io/org/app:1", "localhost:5000/mirror/app:1"},
		{"ghcr.io/organization/app:1", "ghcr.io/organization/app:1"},
		{"quay.io/x/y", "quay.io/x/y"},
	} {
		if got := mirrors.rewrite(tc.image); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.image, got, tc.want)
		}
	}
}

func TestMirrorConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("TIMMY_HOME", home)
	t.Setenv("TIMMY_MIRRORS", "")
	path := filepath.Join(home, "config.yaml")
	if err := os.WriteFile(path, []byte("mirrors:\n  docker.io: file.example.com/hub\n  ghcr.io: file.example.com/ghcr\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TIMMY_MIRRORS", "index.docker.io=env.example.com")
	mirrors, err := loadMirrors()
	if err != nil {
		t.Fatal(err)
	}
	if got := mirrors.rewrite("alpine:3"); got != "env.example.com/library/alpine:3" {
		t.Errorf("the variable does not take precedence: %s", got)
	}
	if got := mirrors.rewrite("ghcr.io/a/b"); got != "file.example.com/ghcr/a/b" {
		t.Errorf("config file: %s", got)
	}
	toml := string(mirrors.buildkitRegistries())
	if toml != "[registry.\"docker.io\"]\n  mirrors = [\"env.example.com\"]\n[registry.\"ghcr.io\"]\n  mirrors = [\"file.example.com/ghcr\"]\n" {
		t.Errorf("BuildKit registries:\n%s", toml)
	}
	script := string(mirrors.containerdRegistries())
	for _, want := range []string{`[host."https://env.example.com"]`, `[host."https://file.example.com/v2/ghcr"]`, "override_path = true", "/etc/containerd/certs.d/ghcr.io"} {
		if !strings.Contains(script, want) {
			t.Errorf("containerd hosts lack %s:\n%s", want, script)
		}
	}
	if strings.Count(script, "override_path") != 1 {
		t.Errorf("override_path for a mirror at the root of its registry:\n%s", script)
	}
	for _, bad := range []string{"mirror:\n  docker.io: x.example.com\n", "mirrors: [docker.io]\n"} {
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadMirrors(); err == nil {
			t.Errorf("accepted config %q", bad)
		}
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"docker.io", "docker.io=https://x.example.com", "postgres=x.example.com", "docker.io=x.example.com/a:1", "Postgres=x.example.com/p"} {
		t.Setenv("TIMMY_MIRRORS", bad)
		if _, err := loadMirrors(); err == nil {
			t.Errorf("accepted TIMMY_MIRRORS=%s", bad)
		}
	}
}

type ownKeychain struct{}

func (ownKeychain) Resolve(authn.Resource) (authn.Authenticator, error) {
	return &authn.Basic{Username: "own"}, nil
}

// A client's credentials for Docker Hub do not go to the mirror of Docker Hub.
func TestClientCredentialsStayWithTheirRegistry(t *testing.T) {
	d := &daemon{cmd: Command{keychain: ownKeychain{}}}
	r := httptest.NewRequest("POST", "/images/create", nil)
	r.Header.Set("X-Registry-Auth", base64.URLEncoding.EncodeToString([]byte(`{"username":"client","password":"secret"}`)))
	keychain := d.registryAuth(r, "docker.io/library/postgres:16")
	for _, tc := range []struct{ image, user string }{{"postgres", "client"}, {"artifacts.example.com/dockerhub/library/postgres", "own"}} {
		ref, err := name.ParseReference(tc.image)
		if err != nil {
			t.Fatal(err)
		}
		a, err := keychain.Resolve(ref.Context())
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := a.Authorization()
		if err != nil || cfg.Username != tc.user {
			t.Errorf("%s: credentials of %q, want %q (%v)", tc.image, cfg.Username, tc.user, err)
		}
	}
}

// An image that a mirror serves is stored under its own name.
func TestPullThroughMirror(t *testing.T) {
	testRegistry(t)
	state := t.TempDir()
	t.Setenv("TIMMY_HOME", state)
	t.Setenv("TIMMY_MIRRORS", "docker.io=registry.example.test/hub")
	layer, err := random.Layer(256, "application/vnd.oci.image.layer.v1.tar+gzip")
	if err != nil {
		t.Fatal(err)
	}
	img := testImage(t, hostPlatform().Architecture, layer)
	quiet := Command{Stdout: io.Discard, Stderr: io.Discard}
	if err := quiet.pushTags(t.Context(), img, mustDigest(t, img), []string{"registry.example.test/hub/library/alpine:3"}); err != nil {
		t.Fatal(err)
	}
	var progress strings.Builder
	cmd := Command{Stdout: io.Discard, Stderr: &progress}
	if _, err := cmd.pullImage(t.Context(), state, "docker.io/library/alpine:3", hostPlatform()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(progress.String(), "from registry.example.test/hub/library/alpine:3") {
		t.Errorf("progress does not name the mirror: %s", progress.String())
	}
	got, err := cmd.resolveRunImage(t.Context(), state, runOptions{image: "docker.io/library/alpine:3", platform: hostPlatform(), pull: "never"})
	if err != nil {
		t.Fatal(err)
	}
	if mustDigest(t, got) != mustDigest(t, img) {
		t.Error("stored a different image")
	}
}
