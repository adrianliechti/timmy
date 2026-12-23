package share

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/virtiofs"
)

// Exercise the fallback even on a Windows runner with the privilege to
// create native symlinks. Nothing about the link lives in the first share.
func TestLXLinks(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.Mkdir("bin", 0755); err != nil {
		t.Fatal(err)
	}
	links := map[string]string{
		"lib64": "lib", "bin/python": "/usr/bin/python3",
		"bin/relative": "../lib/λ", "dangling": "../../missing",
	}
	for name, target := range links {
		if err := makeLXLink(root, target, name); err != nil {
			t.Fatalf("make %s: %v", name, err)
		}
	}
	if err := makeLXLink(root, "other", "lib64"); !errors.Is(err, os.ErrExist) {
		t.Errorf("replaced a link: %v", err)
	}
	for _, name := range []string{"../escape", "lib64/escape", "dangling/escape"} {
		if err := makeLXLink(root, "file", name); err == nil {
			t.Errorf("made a link through %q", name)
		}
	}
	if err := makeLXLink(root, strings.Repeat("x", 16384), "long"); !errors.Is(err, virtiofs.ENAMETOOLONG) {
		t.Errorf("oversized link: %v", err)
	}
	if err := root.WriteFile("empty", nil, 0644); err != nil {
		t.Fatal(err)
	}
	s, err := Open(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now, uid := time.Now(), uint32(42)
	if err := s.FS.SetAttr("lib64", nil, virtiofs.SetAttr{UID: &uid, Mtime: &now}); err != nil {
		t.Fatal(err)
	}
	if err := s.FS.Rename("bin", "tools", 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	ro, err := Open(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	for name, target := range links {
		name = strings.Replace(name, "bin/", "tools/", 1)
		a, err := ro.FS.Stat(name)
		if err != nil || a.Mode != virtiofs.ModeSymlink|0777 || a.Size != uint64(len(target)) || name == "lib64" && a.UID != uid {
			t.Errorf("stat %s: %+v, %v", name, a, err)
		}
		if got, err := ro.FS.Readlink(name); err != nil || got != target {
			t.Errorf("readlink %s: %q, %v", name, got, err)
		}
	}
	entries, err := ro.FS.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	modes := map[string]uint32{}
	for _, entry := range entries {
		modes[entry.Name] = entry.Mode
	}
	if len(modes) != 4 || modes["lib64"] != virtiofs.ModeSymlink || modes["dangling"] != virtiofs.ModeSymlink ||
		modes["tools"] != virtiofs.ModeDir || modes["empty"] != virtiofs.ModeRegular {
		t.Fatalf("entries: %v", modes)
	}
	if err := ro.FS.Symlink("lib", "another", virtiofs.Owner{}); !errors.Is(err, virtiofs.EROFS) {
		t.Errorf("symlink in a read-only share: %v", err)
	}
	if err := ro.Close(); err != nil {
		t.Fatal(err)
	}
	if err := root.Remove("lib64"); err != nil {
		t.Fatal(err)
	}
}
