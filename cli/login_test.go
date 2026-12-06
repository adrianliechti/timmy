package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

func loginWithInput(t *testing.T, input string, args ...string) (string, error) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(input); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err = (Command{Stdin: f, Stdout: &out, Stderr: &out}).Run(t.Context(), append([]string{"registry", "login"}, args...))
	return out.String(), err
}

func TestLogin(t *testing.T) {
	testRegistry(t)
	reg := "new.example.test"
	args := []string{reg, "-u", "test", "--password-stdin"}
	if out, err := loginWithInput(t, "password\r\n", args...); err != nil || out != "Login Succeeded\n" {
		t.Fatalf("login: %q, %v", out, err)
	}
	p := filepath.Join(os.Getenv("DOCKER_CONFIG"), "config.json")
	before, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args  []string
		input string
	}{
		{args, "wrong\n"},
		{args, "\n"},
		{[]string{reg, "--password-stdin"}, "wrong\n"},
		{[]string{"example.org/path", "-u", "test", "-p", "wrong"}, ""},
	} {
		if out, err := loginWithInput(t, tc.input, tc.args...); err == nil || strings.Contains(out, "wrong") || strings.Contains(out, "Succeeded") {
			t.Fatalf("unexpected login result %q, %v", out, err)
		}
	}
	after, err := os.ReadFile(p)
	if err != nil || !bytes.Equal(after, before) {
		t.Fatalf("failed login changed config: %v", err)
	}
	for _, host := range []string{reg, "registry.example.test"} {
		if _, err := loginWithInput(t, "", host); err != nil {
			t.Fatalf("reuse saved login for %s: %v", host, err)
		}
	}
	for _, host := range []string{"", "docker.io", "registry-1.docker.io", authn.DefaultAuthKey} {
		reg, err := loginRegistry(host)
		if err != nil || reg.RegistryStr() != name.DefaultRegistry {
			t.Fatalf("Docker Hub alias %q: %s, %v", host, reg, err)
		}
	}
}

func TestBuildCredentialHelper(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture helper uses /bin/sh")
	}
	testRegistry(t)
	dir := os.Getenv("DOCKER_CONFIG")
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"credHelpers":{"private.example.test":"fixture"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	fixture := `#!/bin/sh
case "$1" in
store) cat >"$DOCKER_CONFIG/fixture-creds" ;;
get) read -r server; [ "$server" = private.example.test ] && cat "$DOCKER_CONFIG/fixture-creds" ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "docker-credential-fixture"), []byte(fixture), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := loginWithInput(t, "password\n", "-u", "test", "--password-stdin", "private.example.test"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		token, registry string
		status          string
		user, secret    string
	}{
		{"wrong", "private.example.test", "unauthorized", "", ""},
		{"build-token", "private.example.test", "ok", "test", "password"},
		{"build-token", "anonymous.example.test", "ok", "", ""},
		{"build-token", "invalid.example/path", "invalid registry", "", ""},
		{"build-token", "", "invalid registry", "", ""},
	} {
		// As the helper sends it: the registry with a line's end of the
		// helper's own.
		var answer bytes.Buffer
		serveBuildCredential(t.Context(), struct {
			io.Reader
			io.Writer
		}{strings.NewReader(tc.token + "\n" + tc.registry + "\n"), &answer}, "build-token", authn.DefaultKeychain)
		status, rest, _ := strings.Cut(answer.String(), "\n")
		if status != tc.status {
			t.Fatalf("%s: %q", tc.registry, answer.String())
		}
		if status == "ok" {
			var c struct{ Username, Secret string }
			if err := json.Unmarshal([]byte(rest), &c); err != nil || c.Username != tc.user || c.Secret != tc.secret {
				t.Fatalf("%s: unexpected helper credentials, %v", tc.registry, err)
			}
		}
	}
}

func TestGuestPrivateBase(t *testing.T) {
	if os.Getenv("TIMMY_TEST_GUEST") != "1" {
		t.Skip("set TIMMY_TEST_GUEST=1 to boot Roomette")
	}
	testRegistry(t)
	if os.Getenv("TIMMY_HOME") == "" {
		t.Setenv("TIMMY_HOME", t.TempDir())
	}
	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), "go", "build", "-ldflags=-s -w", "-o", filepath.Join(dir, "private-registry"), filepath.Join("testdata", "private-registry.go"))
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("compile registry: %s (%v)", out, err)
	}
	if _, err := loginWithInput(t, "password\n", "127.0.0.1:5051", "-u", "test", "--password-stdin"); err != nil {
		t.Fatal(err)
	}
	// Keep the test registry private to this VM. The worker and buildctl
	// use the same credential forwarding path as for any other base image.
	orig := workerScript
	t.Cleanup(func() { workerScript = orig })
	workerScript = `set -eu
tar -xf /dev/vdc -C /run private-registry
/run/private-registry >/run/test-registry.log 2>&1 &
registry_pid=$!
until [ -f /run/test-registry.ready ]; do
    kill -0 "$registry_pid" || { cat /run/test-registry.log >&2; exit 1; }
    sleep 1
done
` + orig
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM 127.0.0.1:5051/test/base:private\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const tag = "registry.example.test/private-result:verified"
	if err := (Command{}).Run(t.Context(), []string{"build", "--pull", "--push", "-t", tag, dir}); err != nil {
		t.Fatal(err)
	}
	img, err := remote.Image(name.MustParseReference(tag), remote.WithAuthFromKeychain(authn.DefaultKeychain))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := img.ConfigFile()
	if err != nil || cfg.Config.Labels["test.private-base"] != "verified" {
		t.Fatalf("private base label missing: %v", err)
	}
}
