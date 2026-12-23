//go:build !windows

package cli

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// The guest's fill_volume finds the directory as the container would, and
// sends what it has. It runs here with the host's bash, GNU tar and find
// for the guest's.
func TestFillVolumeScript(t *testing.T) {
	if out, err := exec.Command("tar", "--version").Output(); err != nil || !strings.Contains(string(out), "GNU tar") {
		t.Skip("needs GNU tar")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("needs bash")
	}
	root := t.TempDir()
	at := func(name string) string { return filepath.Join(root, filepath.FromSlash(name)) }
	for _, dir := range []string{"etc", "srv/www/locked", "var"} {
		if err := os.MkdirAll(at(dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range map[string]string{"etc/passwd": "root:x:0:0", "srv/www/index.html": "hello", "srv/www/locked/file": "fixed"} {
		if err := os.WriteFile(at(name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"srv/www/same": "srv/www/index.html", "srv/www/passwd": "etc/passwd"} {
		if err := os.Link(at(target), at(link)); err != nil {
			t.Fatal(err)
		}
	}
	// The target goes through links, as /var/run does to /run.
	for link, target := range map[string]string{"srv/www/abs": "/etc/passwd", "web": "srv/www", "var/site": "../web", "loop": "loop", "top": "/"} {
		if err := os.Symlink(target, at(link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(at("srv/www/fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(at("srv/www/locked"), 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(at("srv/www/locked"), 0755) })

	fill := func(target string) (string, error) {
		t.Helper()
		vol := t.TempDir()
		fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		if err != nil {
			t.Fatal(err)
		}
		host, guest := os.NewFile(uintptr(fds[0]), "host"), os.NewFile(uintptr(fds[1]), "guest")
		c, err := net.FileConn(host)
		host.Close()
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		cmd := exec.Command("bash", "-c", "set -eu\n"+containerPathScript+volumeFillScript+`fill_volume "$1" "$2" 3`, "bash", root, target)
		cmd.ExtraFiles = []*os.File{guest}
		var stderr strings.Builder
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		guest.Close()
		err = receiveVolumeFill(c, vol, func(string, int, int) {}, nil)
		c.Close()
		if waitErr := cmd.Wait(); err == nil && waitErr != nil {
			t.Fatalf("fill_volume %s: %v\n%s", target, waitErr, &stderr)
		}
		t.Cleanup(func() { os.Chmod(filepath.Join(vol, "locked"), 0755) })
		return vol, err
	}
	vol, err := fill("/var/site/")
	if err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(vol, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	// A hard link to a file elsewhere is a file of its own, as in Docker.
	if read("index.html") != "hello" || read("locked/file") != "fixed" || read("same") != "hello" || read("passwd") != "root:x:0:0" {
		t.Fatal("files of the image are missing")
	}
	a, _ := os.Stat(filepath.Join(vol, "index.html"))
	b, _ := os.Stat(filepath.Join(vol, "same"))
	if !os.SameFile(a, b) {
		t.Error("the hard links are two files")
	}
	if link, err := os.Readlink(filepath.Join(vol, "abs")); err != nil || link != "/etc/passwd" {
		t.Fatalf("symlink: %q, %v", link, err)
	}
	if _, err := os.Lstat(filepath.Join(vol, "fifo")); err == nil {
		t.Error("the FIFO was copied")
	}
	if info, err := os.Stat(filepath.Join(vol, "locked")); err != nil || info.Mode().Perm() != 0755 {
		t.Errorf("mode of locked: %v", err)
	}
	// Nothing comes from a file, a path that is not there, or the whole file
	// system.
	for _, target := range []string{"/etc/passwd", "/missing", "/top", "/srv/..", "/web/index.html"} {
		vol, err := fill(target)
		if err != nil {
			t.Fatalf("%s: %v", target, err)
		}
		if entries, _ := os.ReadDir(vol); len(entries) != 0 {
			t.Fatalf("%s filled the volume with %v", target, entries)
		}
	}
	if _, err := fill("/loop/x"); err == nil || err.Error() != "too many symbolic links in /loop/x" {
		t.Fatalf("followed a loop: %v", err)
	}
}
