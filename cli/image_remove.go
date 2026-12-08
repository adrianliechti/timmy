package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/distribution/reference"
	"github.com/docker/go-units"
	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// removeImages removes names from the store, or with all every one. An image
// that loses its last name is deleted, along with each blob and disk that
// no remaining image needs. That includes what an earlier build or pull left
// behind when it moved a tag to a newer image.
//
// The other images are still removed when one is not found, which with force
// is no error.
func (cmd Command) removeImages(ctx context.Context, state string, names []string, all, force bool) error {
	dir := filepath.Join(state, "images")
	lock, err := lockStore(ctx, dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	idx, err := openStore(dir)
	if err != nil {
		return err
	}
	catalog, err := idx.IndexManifest()
	if err != nil {
		return err
	}
	var removed []v1.Descriptor
	var failed []error
	if all {
		removed, catalog.Manifests = catalog.Manifests, nil
	}
	for _, name := range names {
		targets, err := removalTargets(catalog.Manifests, name)
		if errors.Is(err, errNoImage) && force {
			continue
		}
		if err != nil {
			failed = append(failed, err)
			continue
		}
		for _, target := range targets {
			catalog.Manifests = slices.DeleteFunc(catalog.Manifests, func(d v1.Descriptor) bool {
				return d.Digest == target.Digest && d.Annotations[imageName] == target.Annotations[imageName]
			})
		}
		removed = append(removed, targets...)
	}
	if len(removed) > 0 {
		// Find what the remaining images need before the catalog changes, so
		// that a store which cannot be read is left as it was.
		keep := map[v1.Hash]bool{}
		if err := storedBlobs(dir, catalog.Manifests, func(d v1.Descriptor) { keep[d.Digest] = true }); err != nil {
			return err
		}
		if err := writeCatalog(dir, catalog); err != nil {
			return err
		}
		freed := sweep(filepath.Join(dir, "blobs"), "", keep) + sweepRootfs(state, keep)
		for _, d := range removed {
			fmt.Fprintln(cmd.Stdout, familiarImage(cmp.Or(d.Annotations[imageName], d.Digest.String())))
		}
		fmt.Fprintf(cmd.Stderr, "Reclaimed %s of disk space\n", units.HumanSizeWithPrecision(float64(freed), 3))
	}
	return errors.Join(failed...)
}

// removalTargets returns the catalog entries that one argument of image
// delete names: the entry of a tag, or every entry of an image ID or of a
// digest in a repository.
func removalTargets(entries []v1.Descriptor, raw string) ([]v1.Descriptor, error) {
	var found []v1.Descriptor
	if imageID.MatchString(raw) {
		for _, d := range entries {
			if !strings.HasPrefix(d.Digest.Hex, strings.TrimPrefix(raw, "sha256:")) {
				continue
			}
			if len(found) > 0 && found[0].Digest != d.Digest {
				return nil, fmt.Errorf("ambiguous image ID %s", raw)
			}
			found = append(found, d)
		}
	} else {
		ref, err := reference.ParseDockerRef(raw)
		if err != nil {
			return nil, err
		}
		pinned, _ := ref.(reference.Digested)
		for _, d := range entries {
			name := d.Annotations[imageName]
			if name == ref.String() {
				return []v1.Descriptor{d}, nil
			}
			if pinned == nil || pinned.Digest().String() != d.Digest.String() {
				continue
			}
			if named, err := reference.ParseNormalizedNamed(name); err == nil && named.Name() == ref.Name() {
				found = append(found, d)
			}
		}
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("%w: %s", errNoImage, raw)
	}
	return found, nil
}

// sweepRootfs removes the files to run the images that are not in keep: the
// disk of each, its accounts, the lock that the disk is made under, and what
// an older timmy flattened. It returns the space that they took.
func sweepRootfs(state string, keep map[v1.Hash]bool) (freed int64) {
	for _, suffix := range []string{".img", ".json", ".lock", ".tar"} {
		freed += sweep(filepath.Join(state, "rootfs"), suffix, keep)
	}
	return freed
}

// sweep removes the files below dir that are named by a digest, plus suffix,
// which is not in keep, and returns the space that they took. It also removes what an
// interrupted writer left there, since the caller holds the lock that every
// writer of blobs takes. A file that a running container still has open stays
// readable to it, or on Windows cannot be removed yet and goes with the next
// removal.
func sweep(dir, suffix string, keep map[v1.Hash]bool) (freed int64) {
	filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		hex, ok := strings.CutSuffix(entry.Name(), suffix)
		if !ok {
			return nil
		}
		algorithm := "sha256"
		if suffix == "" {
			algorithm = filepath.Base(filepath.Dir(path))
		}
		if keep[v1.Hash{Algorithm: algorithm, Hex: hex}] {
			return nil
		}
		if info, err := entry.Info(); err == nil {
			// An image's disk is sparse: it takes less than its size.
			used := min(info.Size(), allocated(path, info))
			if os.Remove(path) == nil {
				freed += used
			}
		}
		return nil
	})
	return freed
}
