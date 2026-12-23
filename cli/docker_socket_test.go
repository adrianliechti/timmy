package cli

import (
	"io"
	"path/filepath"
	"slices"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
)

func TestDockerSocketMounts(t *testing.T) {
	const socket = "/var/run/docker.sock"
	o, err := parseRun([]string{
		"-v", socket + ":/api:ro",
		"--mount", "type=bind,src=/" + socket + ",dst=/other",
		"-v", "data:" + socket,
		"app",
	}, io.Discard, "timmy")
	if err != nil {
		t.Fatal(err)
	}
	files, sockets := o.daemon.splitVolumes(o.volumes)
	if !slices.Equal(files, []volume{{source: "data", target: socket, named: true}}) ||
		!slices.Equal(sockets, []volume{{source: socket, target: "/api", readonly: true}, {source: "/" + socket, target: "/other"}}) {
		t.Fatalf("standalone mounts: files %+v, sockets %+v", files, sockets)
	}

	// Some clients use the daemon's actual socket or named pipe. Only the
	// source selects the relay. A bind at the usual destination is a file
	// share when it has any other source.
	for _, endpoint := range []string{filepath.Join(t.TempDir(), "timmy.sock"), "//./pipe/timmy-test"} {
		d := &daemon{socket: endpoint}
		bind := t.TempDir()
		host := &container.HostConfig{
			Binds:  []string{socket + ":/api", bind + ":" + socket},
			Mounts: []mount.Mount{{Type: mount.TypeBind, Source: endpoint, Target: "/client"}},
		}
		volumes, _, err := d.containerMounts(host)
		if err != nil {
			t.Fatal(err)
		}
		files, sockets := d.splitVolumes(volumes)
		if !slices.Equal(files, []volume{{source: bind, target: socket}}) ||
			!slices.Equal(sockets, []volume{{source: socket, target: "/api"}, {source: endpoint, target: "/client"}}) {
			t.Fatalf("daemon mounts: files %+v, sockets %+v", files, sockets)
		}
		host.Mounts[0].Target = "/api"
		if _, _, err := d.containerMounts(host); err == nil {
			t.Error("accepted a duplicate socket target")
		}
		host.Mounts[0] = mount.Mount{Type: mount.TypeBind, Source: filepath.Join(bind, "docker.sock"), Target: "/client"}
		if _, _, err := d.containerMounts(host); err == nil {
			t.Error("accepted a missing bind source")
		}
	}
}
