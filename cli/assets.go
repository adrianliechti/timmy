package cli

import (
	_ "embed"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/adrianliechti/roomette"
	"github.com/adrianliechti/roomette/zdisk"
)

// The guest's root file system is Alpine with BuildKit, crun and tini.
// internal/guest/build.sh builds it with Docker from the Dockerfile there
// and compresses it. The guest gets the image's bytes: what it reads is
// decompressed here, from the executable.
//
//go:embed assets/guest.erofs.zst
var guestImage string

func embeddedDisk(data string) (roomette.Disk, error) {
	image, err := zdisk.Open(strings.NewReader(data), int64(len(data)))
	if err != nil {
		return roomette.Disk{}, err
	}
	return roomette.Disk{Image: image, Size: image.Size()}, nil
}

// The first disk is the read-only root file system for both builds and runs.
func (disks *guestDisks) boot() ([]byte, error) {
	kernelPath := os.Getenv("ROOMETTE_KERNEL")
	if checkout := os.Getenv("ROOMETTE_DIR"); kernelPath == "" && checkout != "" {
		kernelPath = filepath.Join(checkout, "bundle", "roomette.wasm")
	}
	kernel, err := roomette.KernelBytes(kernelPath)
	if err != nil {
		return nil, err
	}
	distro := os.Getenv("ROOMETTE_DISTRO")
	if distro == "" {
		disk, err := embeddedDisk(guestImage)
		if err != nil {
			return nil, err
		}
		*disks = append(*disks, disk)
		return kernel, nil
	}
	// An image of the user's own: as build.sh leaves it, compressed, or
	// an image as it is.
	if err := disks.open(distro, true, 0); err != nil {
		return nil, err
	}
	root := &(*disks)[len(*disks)-1]
	info, err := root.File.Stat()
	if err != nil {
		return nil, err
	}
	switch image, err := zdisk.Open(root.File, info.Size()); {
	case err == nil:
		// The file stays the disk's, so that closing the disks closes it.
		root.Image, root.Size = image, image.Size()
	case !errors.Is(err, zdisk.ErrFormat):
		return nil, err
	}
	return kernel, nil
}
