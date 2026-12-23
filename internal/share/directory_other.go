//go:build !windows

package share

import (
	"os"

	"github.com/adrianliechti/roomette/virtiofs"
)

type directory = virtiofs.Dir

func newDirectory(name string) (*directory, error) { return virtiofs.NewDir(name) }

// Symlink makes a link while filling a volume from an image.
func Symlink(root *os.Root, target, name string) error { return root.Symlink(target, name) }
