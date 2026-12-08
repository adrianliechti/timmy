package cli

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/gofrs/flock"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
)

func stateDir() (string, error) {
	if p := os.Getenv("TIMMY_HOME"); p != "" {
		return filepath.Abs(p)
	}
	p, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(p, ".timmy"), nil
}

// Replace a completed file on the same filesystem. Existing tags and archives
// remain readable while a build, download or export is still in progress.
func writeAtomic(path string, write func(io.Writer) error) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".timmy-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = write(f)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// rootfsCacheEntries is the number of images whose disks rootfsDisk keeps.
// Each takes a little more space than its image unpacked.
const rootfsCacheEntries = 8

// pruneRootfs removes the files of all but the images used last, among
// them keep's: the disk, its accounts and the lock that the disk is made
// under, which are named by the image's digest. It also removes what
// interrupted runs left half written, and the flattened images that runs
// read before images had disks. A file that another run still reads stays
// readable to it, or on Windows cannot be removed yet.
func pruneRootfs(dir, keep string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type image struct {
		files []string
		used  time.Time
	}
	images := map[string]*image{}
	kept, _, _ := strings.Cut(filepath.Base(keep), ".")
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if strings.HasPrefix(entry.Name(), ".timmy-") {
			// A run that started within the hour may still be writing it.
			if time.Since(info.ModTime()) > time.Hour {
				os.Remove(path)
			}
			continue
		}
		if strings.HasSuffix(entry.Name(), ".tar") {
			// An older timmy that runs at the same time may be about to
			// read it.
			if time.Since(info.ModTime()) > time.Minute {
				os.Remove(path)
			}
			continue
		}
		digest, _, ok := strings.Cut(entry.Name(), ".")
		if !ok || digest == kept {
			continue
		}
		if images[digest] == nil {
			images[digest] = &image{}
		}
		i := images[digest]
		i.files = append(i.files, path)
		if info.ModTime().After(i.used) {
			i.used = info.ModTime()
		}
	}
	sorted := slices.SortedFunc(maps.Values(images), func(a, b *image) int { return b.used.Compare(a.used) })
	for i := rootfsCacheEntries - 1; i < len(sorted); i++ {
		// A run that used an image within the minute may not have opened its
		// files yet. The services of a project start at the same time.
		if time.Since(sorted[i].used) > time.Minute {
			for _, path := range sorted[i].files {
				os.Remove(path)
			}
		}
	}
}

const imageName = "io.containerd.image.name"

// Save immutable blobs first, then commit all tag changes in a single rename.
// Each build has a private export directory so failed solves cannot retag images.
func saveLayout(ctx context.Context, dir, result string, incoming []v1.Descriptor) (v1.ImageIndex, error) {
	lock, err := lockStore(ctx, dir)
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	idx, err := openStore(dir)
	if err != nil {
		return nil, err
	}
	current, err := idx.IndexManifest()
	if err != nil {
		return nil, err
	}
	if result != "" {
		graph := archiveGraph{src: result, dst: dir, copied: map[v1.Hash]bool{}}
		for _, d := range incoming {
			if _, err := graph.image(ctx, d); err != nil {
				return nil, err
			}
		}
	}
	// A new name for an image that is already here brings no blobs. The image
	// may have been removed since the caller found it in the catalog.
	for _, d := range incoming {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(blobName(d.Digest)))); err != nil {
			return nil, fmt.Errorf("%w: %s", errNoImage, d.Digest)
		}
	}
	for _, next := range incoming {
		if next.MediaType.IsImage() {
			// BuildKit gives an image of one platform the platform of its
			// own machine, which need not be the image's.
			if p, err := manifestPlatform(dir, next); err == nil {
				next.Platform = p
			}
		}
		current.Manifests = slices.DeleteFunc(current.Manifests, func(old v1.Descriptor) bool {
			return old.Annotations[imageName] == next.Annotations[imageName] &&
				(next.Annotations[imageName] != "" || old.Digest == next.Digest)
		})
		current.Manifests = append(current.Manifests, next)
	}
	if err = writeAtomic(filepath.Join(dir, "oci-layout"), func(w io.Writer) error {
		_, err := io.WriteString(w, `{"imageLayoutVersion":"1.0.0"}`)
		return err
	}); err != nil {
		return nil, err
	}
	if err := writeCatalog(dir, current); err != nil {
		return nil, err
	}
	return layout.ImageIndexFromPath(dir)
}

// manifestPlatform is the platform of an image's manifest in the store,
// as its config says.
func manifestPlatform(dir string, d v1.Descriptor) (*v1.Platform, error) {
	raw, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(blobName(d.Digest))))
	if err != nil {
		return nil, err
	}
	m, err := v1.ParseManifest(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	f, err := os.Open(filepath.Join(dir, filepath.FromSlash(blobName(m.Config.Digest))))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	config, err := v1.ParseConfigFile(f)
	if err != nil {
		return nil, err
	}
	if config.OS == "" || config.Architecture == "" {
		return d.Platform, nil
	}
	return &v1.Platform{OS: config.OS, Architecture: config.Architecture, Variant: config.Variant, OSVersion: config.OSVersion}, nil
}

func writeCatalog(dir string, catalog *v1.IndexManifest) error {
	return writeAtomic(filepath.Join(dir, "index.json"), func(w io.Writer) error { return json.NewEncoder(w).Encode(catalog) })
}

// lockStore serializes changes to the catalog and to the blobs it names.
// Readers take no lock: a blob never changes, and the catalog is replaced whole.
func lockStore(ctx context.Context, dir string) (*flock.Flock, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	lock := flock.New(filepath.Join(dir, "index.lock"))
	locked, err := lock.TryLockContext(ctx, 25*time.Millisecond)
	if err != nil {
		return nil, err
	}
	if !locked {
		return nil, errors.New("could not lock the image store")
	}
	return lock, nil
}

func openStore(dir string) (v1.ImageIndex, error) {
	idx, err := layout.ImageIndexFromPath(dir)
	if os.IsNotExist(err) {
		return empty.Index, nil
	}
	if err != nil {
		return nil, err
	}
	return idx, nil
}

func (cmd Command) buildImage(ctx context.Context, b buildOptions) error {
	state, err := stateDir()
	if err != nil {
		return err
	}
	images := filepath.Join(state, "images")
	if err = os.MkdirAll(images, 0700); err != nil {
		return err
	}
	lock := flock.New(filepath.Join(state, "builder.lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !locked {
		// Another build has the cache, or the builder of timmy daemon,
		// which ends two minutes after its last build.
		fmt.Fprintln(cmd.Stderr, "Waiting for another build of timmy to end")
		if _, err := lock.TryLockContext(ctx, 250*time.Millisecond); err != nil {
			return err
		}
	}
	defer lock.Close()
	b.Result, err = os.MkdirTemp(state, ".build-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(b.Result)
	b.Disk = filepath.Join(state, "buildkit.img")
	if err = cmd.runGuest(ctx, b.job, cmd.Stdout); err != nil {
		return err
	}

	idx, desc, err := resultDescriptor(b.Result)
	if err != nil {
		return err
	}
	manifest, err := idx.IndexManifest()
	if err != nil {
		return err
	}
	if _, err := saveLayout(ctx, images, b.Result, manifest.Manifests); err != nil {
		return err
	}
	fmt.Fprintln(cmd.Stderr, "Built", desc.Digest)
	if b.output != "" {
		if err = writeAtomic(b.output, func(w io.Writer) error { return writeArchive(b.Result, w) }); err != nil {
			return err
		}
		fmt.Fprintln(cmd.Stderr, "Wrote", b.output)
	}
	if b.load {
		// Docker is an optional import destination. All Dockerfile instructions
		// have already completed and the Roomette VM has shut down.
		if err = cmd.loadDocker(ctx, b.Result); err != nil {
			return err
		}
	}
	if b.push {
		return cmd.pushResult(ctx, idx, desc, b.tags)
	}
	return nil
}

func resultDescriptor(dir string) (v1.ImageIndex, v1.Descriptor, error) {
	idx, err := layout.ImageIndexFromPath(dir)
	if err != nil {
		return nil, v1.Descriptor{}, err
	}
	m, err := idx.IndexManifest()
	if err != nil {
		return nil, v1.Descriptor{}, err
	}
	if len(m.Manifests) == 0 {
		return nil, v1.Descriptor{}, errors.New("BuildKit exported an empty OCI layout")
	}
	desc := m.Manifests[0]
	for _, d := range m.Manifests[1:] {
		if d.Digest != desc.Digest {
			return nil, desc, errors.New("expected all exported tags to refer to the same build")
		}
	}
	return idx, desc, nil
}

// pushSaved publishes a local tag: all of the image that is in the store, or
// with platform only that variant of it.
func (cmd Command) pushSaved(ctx context.Context, state, tag string, platform *v1.Platform) error {
	idx, err := layout.ImageIndexFromPath(filepath.Join(state, "images"))
	if err == nil {
		manifest, err := idx.IndexManifest()
		if err != nil {
			return err
		}
		for _, desc := range manifest.Manifests {
			if desc.Annotations[imageName] == tag {
				var add cachedImage
				if platform != nil {
					add, err = platformImage(idx, desc, *platform, "")
				} else {
					add, err = cachedArtifact(idx, desc)
				}
				if err != nil {
					return err
				}
				digest, err := add.Digest()
				if err != nil {
					return err
				}
				return cmd.pushTags(ctx, add, digest, []string{tag})
			}
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	// Images made by the earlier guest Docker CLI are still on its own disk.
	disk := filepath.Join(state, "builder.img")
	if _, err := os.Stat(disk); os.IsNotExist(err) {
		return fmt.Errorf("no local image tagged %s", tag)
	} else if err != nil {
		return err
	}
	lock := flock.New(filepath.Join(state, "builder.lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !locked {
		return fmt.Errorf("another operation is using %s", state)
	}
	defer lock.Close()
	f, err := os.CreateTemp("", "timmy-legacy-*.tar")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = cmd.runGuest(ctx, job{LegacyTag: tag, Disk: disk}, f)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return cmd.pushArchive(ctx, f.Name(), []string{tag})
}

func writeArchive(dir string, w io.Writer) error {
	tw := tar.NewWriter(w)
	err := fs.WalkDir(os.DirFS(dir), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unexpected OCI export entry %s", path)
		}
		h, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		h.Name = path
		if err = tw.WriteHeader(h); err != nil {
			return err
		}
		f, err := os.Open(filepath.Join(dir, filepath.FromSlash(path)))
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return err
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

func (cmd Command) loadDocker(ctx context.Context, dir string) error {
	process := exec.CommandContext(ctx, "docker", "image", "load")
	r, w := io.Pipe()
	defer r.Close()
	process.Stdin, process.Stdout, process.Stderr = r, cmd.Stdout, cmd.Stderr
	go func() { w.CloseWithError(writeArchive(dir, w)) }()
	err := process.Run()
	if err != nil {
		return fmt.Errorf("import finished OCI image into host Docker: %w", err)
	}
	return nil
}
