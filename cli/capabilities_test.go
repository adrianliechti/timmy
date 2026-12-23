package cli

import (
	"io"
	"net/http"
	"slices"
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/moby/moby/api/types/container"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

func TestGuestCapabilities(t *testing.T) {
	spec := func(flags ...string) *specs.Spec {
		t.Helper()
		o, err := parseRun(append(flags, "app", "true"), io.Discard, "timmy")
		if err != nil {
			t.Fatal(err)
		}
		s, err := containerSpec(v1.Config{}, o, imageAccounts{})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	mount := func(s *specs.Spec, dest string) specs.Mount {
		for _, m := range s.Mounts {
			if m.Destination == dest {
				return m
			}
		}
		return specs.Mount{}
	}
	normal := spec()
	p := normal.Process
	if !p.NoNewPrivileges || !slices.Equal(p.Capabilities.Effective, defaultCapabilities) ||
		slices.Contains(p.Capabilities.Bounding, "CAP_SYS_ADMIN") || !slices.Contains(mount(normal, "/sys").Options, "ro") {
		t.Fatalf("default privileges: %+v", p.Capabilities)
	}
	add := spec("--cap-add", "sys_admin", "--cap-add", "CAP_SYS_ADMIN", "--cap-drop", "aLL")
	c := add.Process.Capabilities
	if !slices.Equal(c.Bounding, []string{"CAP_SYS_ADMIN"}) || !slices.Equal(c.Permitted, c.Bounding) ||
		!slices.Equal(c.Effective, c.Bounding) || !add.Process.NoNewPrivileges || len(add.Linux.MaskedPaths) == 0 {
		t.Fatalf("only SYS_ADMIN: %+v", c)
	}
	c = spec("--cap-add", "ALL", "--cap-drop", "CAP_SYS_ADMIN,sys_boot").Process.Capabilities
	if len(c.Bounding) != len(allCapabilities)-2 || slices.Contains(c.Bounding, "CAP_SYS_ADMIN") || slices.Contains(c.Bounding, "CAP_SYS_BOOT") {
		t.Fatalf("ALL with exceptions: %+v", c)
	}
	c = spec("--user", "1000", "--cap-add", "SYS_ADMIN").Process.Capabilities
	if !slices.Contains(c.Bounding, "CAP_SYS_ADMIN") || len(c.Effective)+len(c.Permitted) != 0 {
		t.Fatalf("non-root capabilities: %+v", c)
	}
	priv := spec("--privileged", "--read-only")
	if !priv.Root.Readonly || priv.Process.NoNewPrivileges || len(priv.Linux.Devices) != 0 ||
		len(priv.Linux.ReadonlyPaths)+len(priv.Linux.MaskedPaths) != 0 || !slices.Equal(priv.Process.Capabilities.Effective, allCapabilities) ||
		mount(priv, "/dev").Type != "tmpfs" || slices.Contains(mount(priv, "/sys").Options, "ro") || mount(priv, "/sys/fs/cgroup").Type != "cgroup" {
		t.Fatalf("privileged: %+v, %+v", priv.Process, priv.Linux)
	}
	for _, flag := range []string{"--cap-add", "--cap-drop"} {
		if _, err := parseRun([]string{flag, "NO_SUCH_CAP", "app"}, io.Discard, "timmy"); err == nil {
			t.Errorf("accepted %s NO_SUCH_CAP", flag)
		}
	}
}

func TestComposeCapabilities(t *testing.T) {
	composeProject(t, map[string]string{"compose.yaml": `
services:
  limited:
    image: app
    cap_drop: [ALL]
    cap_add: [SYS_ADMIN]
  builder:
    image: app
    privileged: true
  bad:
    image: app
    cap_add: [NO_SUCH_CAP]
`})
	p, err := composeSource{}.load(t.Context(), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"limited", "builder", "bad"} {
		o, _, err := serviceOptions(p, p.Services[name], "app", hostPlatform())
		switch name {
		case "limited":
			if err != nil || o.privileged || !slices.Equal(o.capAdd, []string{"SYS_ADMIN"}) || !slices.Equal(o.capDrop, []string{"ALL"}) {
				t.Fatalf("limited: %+v, %v", o, err)
			}
		case "builder":
			if err != nil || !o.privileged {
				t.Fatalf("builder: %+v, %v", o, err)
			}
		case "bad":
			if err == nil {
				t.Fatal("accepted an unknown capability")
			}
		}
	}
}

func TestDaemonCapabilities(t *testing.T) {
	testRegistry(t)
	td := newTestDaemon(t, t.TempDir())
	td.pullImage()
	cfg := container.Config{Image: fakeImage, Cmd: []string{"echo"}}
	td.expect(http.StatusBadRequest, "POST", "/containers/create", container.CreateRequest{
		Config: &cfg, HostConfig: &container.HostConfig{CapAdd: []string{"NO_SUCH_CAP"}},
	})
	for _, host := range []container.HostConfig{{Privileged: true}, {CapDrop: []string{"ALL"}, CapAdd: []string{"SYS_ADMIN"}}} {
		id := td.create("", cfg, host)
		td.must("POST", "/containers/"+id+"/start", nil, nil)
		td.wait(id)
		o := td.guests.last()
		if o.privileged != host.Privileged || !slices.Equal(o.capAdd, host.CapAdd) || !slices.Equal(o.capDrop, host.CapDrop) {
			t.Fatalf("run with %+v: %+v", host, o)
		}
	}
}
