package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// The kernel's /init accepts the embedded image as its root: an EROFS volume
// labelled kwroot, decompressed from the executable and served read-only. It
// is the image of the host's processor. Those of both processors have the
// checksums that the build recorded.
func TestEmbeddedGuestImage(t *testing.T) {
	for _, arch := range []string{"arm64", "amd64"} {
		name := "guest-" + arch + ".erofs.zst"
		sum, err := os.ReadFile(filepath.Join("assets", name+".sha256"))
		if err != nil {
			t.Fatal(err)
		}
		pin := strings.Fields(string(sum))
		if len(pin) != 2 || pin[1] != name {
			t.Fatalf("assets/%s.sha256 is %q, want the SHA-256 of %s", name, sum, name)
		}
		image, err := os.ReadFile(filepath.Join("assets", name))
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%x", sha256.Sum256(image)); got != pin[0] {
			t.Fatalf("assets/%s SHA-256 is %s, want %s: run internal/guest/build.sh", name, got, pin[0])
		}
		if (string(image) == guestImage) != (arch == runtime.GOARCH) {
			t.Fatalf("the executable for %s has the wrong image", runtime.GOARCH)
		}
	}
	t.Setenv("ROOMETTE_DIR", "")
	t.Setenv("ROOMETTE_KERNEL", "")
	t.Setenv("ROOMETTE_DISTRO", "")
	var disks guestDisks
	defer disks.close()
	if _, err := disks.boot(); err != nil {
		t.Fatal(err)
	}
	d := disks[0]
	if d.Image == nil || d.File != nil {
		t.Fatal("expected an embedded read-only disk")
	}
	// All of the image decompresses, in whole sectors.
	image, err := io.ReadAll(io.NewSectionReader(d.Image, 0, d.Size))
	if err != nil || int64(len(image)) != d.Size || d.Size%512 != 0 {
		t.Fatalf("read %d bytes of a disk of %d: %v", len(image), d.Size, err)
	}
	// The superblock is at offset 1024 and holds the volume label at 64.
	sb := image[1024 : 1024+80]
	if magic := binary.LittleEndian.Uint32(sb); magic != 0xe0f5e1e2 {
		t.Fatalf("not an EROFS image: magic %#x", magic)
	}
	if label := string(bytes.TrimRight(sb[64:80], "\x00")); label != "kwroot" {
		t.Fatalf("volume label is %q, want kwroot", label)
	}
}

// An image of the user's own is a file as it is, or a compressed one.
func TestGuestDiskOverride(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ROOMETTE_DIR", "")
	t.Setenv("ROOMETTE_KERNEL", "")
	path := filepath.Join(dir, "guest.erofs")
	if err := os.WriteFile(path, []byte("custom"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ROOMETTE_DISTRO", path)
	var disks guestDisks
	defer disks.close()
	if _, err := disks.boot(); err != nil {
		t.Fatal(err)
	}
	if d := disks[0]; d.File == nil || d.File.Name() != path || !d.ReadOnly || d.Image != nil {
		t.Fatal("expected a read-only file-backed override")
	}

	compressed := filepath.Join(dir, "guest.erofs.zst")
	if err := os.WriteFile(compressed, []byte(guestImage), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ROOMETTE_DISTRO", compressed)
	var again guestDisks
	defer again.close()
	if _, err := again.boot(); err != nil {
		t.Fatal(err)
	}
	if d := again[0]; d.Image == nil || d.File == nil || d.File.Name() != compressed || d.Size <= int64(len(guestImage)) {
		t.Fatal("expected the compressed override to be decompressed from its file")
	}
}

func TestRoometteCheckout(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "bundle"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bundle", "roomette.wasm"), []byte("checkout"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ROOMETTE_DIR", dir)
	t.Setenv("ROOMETTE_KERNEL", "")
	t.Setenv("ROOMETTE_DISTRO", "")
	var disks guestDisks
	defer disks.close()
	kernel, err := disks.boot()
	if err != nil || string(kernel) != "checkout" {
		t.Fatalf("expected kernel from Roomette checkout, got %d bytes and error %v", len(kernel), err)
	}
}
