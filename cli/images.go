package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"github.com/distribution/reference"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/spf13/pflag"
)

const refName = "org.opencontainers.image.ref.name"

var (
	errNoImage  = errors.New("no local image")
	errPlatform = errors.New("image does not contain the requested platform")
	imageID     = regexp.MustCompile(`^(sha256:)?[a-f0-9]{12,64}$`)
)

func localReference(raw string) (string, error) {
	if imageID.MatchString(raw) {
		return raw, nil
	}
	ref, err := reference.ParseDockerRef(raw)
	if err != nil {
		return "", err
	}
	return ref.String(), nil
}

func imagePlatform(s string) (v1.Platform, error) {
	switch s {
	case "linux/arm64", "linux/arm64/v8":
		return v1.Platform{OS: "linux", Architecture: "arm64"}, nil
	case "linux/amd64":
		return v1.Platform{OS: "linux", Architecture: "amd64"}, nil
	default:
		return v1.Platform{}, fmt.Errorf("unsupported platform %q", s)
	}
}

// hostPlatform is the platform of the host's processor, the default of
// builds and runs. Roomette copies most of the code of its images as it is
// and keeps their registers in the processor's, where it rewrites every
// instruction of the other platform's.
func hostPlatform() v1.Platform {
	if runtime.GOARCH == "amd64" {
		return v1.Platform{OS: "linux", Architecture: "amd64"}
	}
	return v1.Platform{OS: "linux", Architecture: "arm64"}
}

// otherPlatform is the platform that Roomette runs besides p.
func otherPlatform(p v1.Platform) v1.Platform {
	if p.Architecture == "amd64" {
		return v1.Platform{OS: "linux", Architecture: "arm64"}
	}
	return v1.Platform{OS: "linux", Architecture: "amd64"}
}

// otherVariant returns the platform of img and whether it is not want's:
// the image had no variant for want, and img is that of the other.
func otherVariant(img v1.Image, want v1.Platform) (v1.Platform, bool) {
	config, err := img.ConfigFile()
	if err != nil {
		return want, false
	}
	return v1.Platform{OS: config.OS, Architecture: config.Architecture}, config.Architecture != want.Architecture
}

// platformFlags are the two ways to choose among the variants of an image:
// --platform, or --arch for the architecture alone.
type platformFlags struct{ platform, arch string }

// chosen reports whether a flag chose the platform.
func (p platformFlags) chosen() bool { return p.platform != "" || p.arch != "" }

func (p *platformFlags) add(f *pflag.FlagSet, usage string) {
	f.StringVar(&p.platform, "platform", "", usage+" (linux/arm64 or linux/amd64)")
	f.StringVarP(&p.arch, "arch", "a", "", "The same by architecture alone (arm64 or amd64)")
}

// get returns the chosen platform, or fallback when no flag was given. With
// neither it returns nil.
func (p platformFlags) get(fallback string) (*v1.Platform, error) {
	name := p.platform
	if name == "" && p.arch != "" {
		name = "linux/" + p.arch
	}
	if name == "" {
		name = fallback
	}
	if name == "" {
		return nil, nil
	}
	platform, err := imagePlatform(name)
	return &platform, err
}

func namedDescriptor(d v1.Descriptor, ref string) v1.Descriptor {
	d.Annotations = maps.Clone(d.Annotations)
	if d.Annotations == nil {
		d.Annotations = map[string]string{}
	}
	delete(d.Annotations, imageName)
	delete(d.Annotations, refName)
	if ref != "" {
		d.Annotations[imageName] = ref
		d.Annotations[refName] = ref
	}
	return d
}

func findImage(entries []v1.Descriptor, ref string) (v1.Descriptor, error) {
	var found v1.Descriptor
	id := imageID.MatchString(ref)
	repo, digest, pinned := strings.Cut(ref, "@")
	for _, d := range entries {
		tag := d.Annotations[imageName]
		if tag == ref {
			return d, nil
		}
		if pinned && digest == d.Digest.String() {
			named, err := reference.ParseNormalizedNamed(tag)
			if err == nil && named.Name() == repo {
				return d, nil
			}
		}
		if id && strings.HasPrefix(d.Digest.Hex, strings.TrimPrefix(ref, "sha256:")) {
			if found.Digest.Hex != "" && found.Digest != d.Digest {
				return d, fmt.Errorf("ambiguous image ID %s", ref)
			}
			found = d
		}
	}
	if found.Digest.Hex != "" {
		return found, nil
	}
	return found, fmt.Errorf("%w: %s", errNoImage, ref)
}

// resolveRunImage returns the image of a run for its platform, from the
// store or the registry as its pull policy says. Where the run may have the
// other platform, an image that has none for this one has its other.
func (cmd Command) resolveRunImage(ctx context.Context, state string, o runOptions) (v1.Image, error) {
	dir := filepath.Join(state, "images")
	platforms := []v1.Platform{o.platform}
	if o.eitherPlatform {
		platforms = append(platforms, otherPlatform(o.platform))
	}
	if o.pull != "always" {
		idx, err := openStore(dir)
		if err != nil {
			return nil, err
		}
		catalog, err := idx.IndexManifest()
		if err != nil {
			return nil, err
		}
		d, err := findImage(catalog.Manifests, o.image)
		if err == nil {
			var img v1.Image
			img, err = platformImage(idx, d, o.platform, "")
			// The other platform's will do for an image that was made for
			// it alone, as one built for it, or one that is not pulled.
			if errors.Is(err, errPlatform) && len(platforms) > 1 && (o.pull == "never" || !listsPlatform(idx, d, o.platform)) {
				img, err = platformImage(idx, d, platforms[1], "")
			}
			if err == nil {
				return img, nil
			}
		}
		if o.pull == "never" || imageID.MatchString(o.image) ||
			(!errors.Is(err, errNoImage) && !errors.Is(err, errPlatform) && !errors.Is(err, os.ErrNotExist)) {
			return nil, err
		}
	}
	if imageID.MatchString(o.image) {
		return nil, fmt.Errorf("cannot pull a local image ID %s", o.image)
	}
	return cmd.pullImage(ctx, state, o.image, platforms...)
}

// listsPlatform reports whether the image of d is made for want, as far as
// the store knows without the image itself.
func listsPlatform(idx v1.ImageIndex, d v1.Descriptor, want v1.Platform) bool {
	if d.Platform != nil {
		return d.Platform.Satisfies(want)
	}
	if d.MediaType.IsIndex() {
		nested, err := idx.ImageIndex(d.Digest)
		if err != nil {
			return false
		}
		m, err := nested.IndexManifest()
		return err == nil && slices.ContainsFunc(m.Manifests, func(child v1.Descriptor) bool { return listsPlatform(nested, child, want) })
	}
	img, err := idx.Image(d.Digest)
	if err != nil {
		return false
	}
	config, err := img.ConfigFile()
	return err == nil && config.OS == want.OS && config.Architecture == want.Architecture
}

// Write the selected image and the original indexes leading to it. Retaining
// registry index digests lets another platform fill the same cache and keeps
// digest-pinned references usable offline.
func platformImage(idx v1.ImageIndex, d v1.Descriptor, want v1.Platform, stage layout.Path) (v1.Image, error) {
	if d.Platform != nil && !d.Platform.Satisfies(want) {
		return nil, errPlatform
	}
	if d.MediaType.IsIndex() {
		nested, err := idx.ImageIndex(d.Digest)
		if err != nil {
			return nil, err
		}
		m, err := nested.IndexManifest()
		if err != nil {
			return nil, err
		}
		for _, child := range m.Manifests {
			img, err := platformImage(nested, child, want, stage)
			if errors.Is(err, errPlatform) || (stage == "" && errors.Is(err, os.ErrNotExist)) {
				continue
			}
			if err == nil && stage != "" {
				raw, e := nested.RawManifest()
				if e != nil {
					return nil, e
				}
				err = stage.WriteBlob(d.Digest, io.NopCloser(bytes.NewReader(raw)))
			}
			return img, err
		}
		return nil, errPlatform
	}
	if !d.MediaType.IsImage() {
		return nil, errPlatform
	}
	img, err := idx.Image(d.Digest)
	if err != nil {
		return nil, err
	}
	config, err := img.ConfigFile()
	if err != nil {
		return nil, err
	}
	if config.OS != want.OS || config.Architecture != want.Architecture {
		return nil, errPlatform
	}
	if stage != "" {
		err = stage.WriteImage(img)
	}
	return img, err
}

// pullImage pulls an image for the first of platforms that the registry has
// it for, or else for the first. A mirror's image is kept under the name of
// the image: the mirror stands in for its registry.
func (cmd Command) pullImage(ctx context.Context, state, image string, platforms ...v1.Platform) (v1.Image, error) {
	mirrors, err := loadMirrors()
	if err != nil {
		return nil, err
	}
	source := mirrors.rewrite(image)
	ref, err := name.ParseReference(source)
	if err != nil {
		return nil, err
	}
	desc, err := remote.Get(ref, remote.WithContext(ctx), remote.WithAuthFromKeychain(cmd.registryKeychain()))
	if err != nil {
		return nil, err
	}
	platform := platforms[0]
	if len(platforms) > 1 {
		if platform, err = remotePlatform(desc, platforms); err != nil {
			return nil, err
		}
	}
	if source != image {
		fmt.Fprintln(cmd.Stderr, "Pulling", image, "from", source, "for", platform.String())
	} else {
		fmt.Fprintln(cmd.Stderr, "Pulling", image, "for", platform.String())
	}
	dir := filepath.Join(state, "images")
	idx, err := openStore(dir)
	if err != nil {
		return nil, err
	}
	m, err := idx.IndexManifest()
	if err != nil {
		return nil, err
	}
	d := namedDescriptor(desc.Descriptor, image)
	for _, cached := range m.Manifests {
		if cached.Digest != d.Digest {
			continue
		}
		img, err := platformImage(idx, cached, platform, "")
		if errors.Is(err, errPlatform) || errors.Is(err, os.ErrNotExist) {
			break
		}
		if err != nil {
			return nil, err
		}
		// Refresh the requested tag even if another tag already had the blobs.
		_, err = saveLayout(ctx, dir, "", []v1.Descriptor{d})
		return img, err
	}
	var add mutate.Appendable
	if desc.MediaType.IsIndex() {
		add, err = desc.ImageIndex()
	} else {
		add, err = desc.Image()
	}
	if err != nil {
		return nil, err
	}
	parent := mutate.AppendManifests(empty.Index, mutate.IndexAddendum{Add: add, Descriptor: desc.Descriptor})
	if _, err := parent.IndexManifest(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(state, 0700); err != nil {
		return nil, err
	}
	stage, err := os.MkdirTemp(state, ".pull-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stage)
	if _, err = platformImage(parent, desc.Descriptor, platform, layout.Path(stage)); err != nil {
		return nil, err
	}
	idx, err = saveLayout(ctx, dir, stage, []v1.Descriptor{d})
	if err != nil {
		return nil, err
	}
	// Resolve the immutable digest from our own snapshot even if another
	// process retags this image before run starts extracting it.
	return platformImage(idx, d, platform, "")
}

// remotePlatform returns the first of platforms that the image of a
// registry has, or else the first.
func remotePlatform(desc *remote.Descriptor, platforms []v1.Platform) (v1.Platform, error) {
	if desc.MediaType.IsIndex() {
		idx, err := desc.ImageIndex()
		if err != nil {
			return v1.Platform{}, err
		}
		m, err := idx.IndexManifest()
		if err != nil {
			return v1.Platform{}, err
		}
		for _, p := range platforms {
			if slices.ContainsFunc(m.Manifests, func(d v1.Descriptor) bool { return d.Platform != nil && d.Platform.Satisfies(p) }) {
				return p, nil
			}
		}
	} else if desc.MediaType.IsImage() {
		img, err := desc.Image()
		if err != nil {
			return v1.Platform{}, err
		}
		config, err := img.ConfigFile()
		if err != nil {
			return v1.Platform{}, err
		}
		for _, p := range platforms {
			if config.OS == p.OS && config.Architecture == p.Architecture {
				return p, nil
			}
		}
	}
	return platforms[0], nil
}

// registryKeychain is where the command finds the credentials of a registry:
// Docker's, unless it was given others.
func (cmd Command) registryKeychain() authn.Keychain {
	if cmd.keychain != nil {
		return cmd.keychain
	}
	return authn.DefaultKeychain
}

// familiarImage shortens a stored reference for display, for example
// docker.io/library/alpine:latest to alpine:latest.
func familiarImage(stored string) string {
	ref, err := reference.ParseNormalizedNamed(stored)
	if err != nil {
		return stored
	}
	return reference.FamiliarString(ref)
}

type cachedImage interface {
	mutate.Appendable
	remote.Taggable
}

// A platform-specific pull may have only part of the registry index. Publish
// the available manifests while keeping complete local indexes byte-for-byte.
func cachedArtifact(idx v1.ImageIndex, d v1.Descriptor) (cachedImage, error) {
	if d.MediaType.IsImage() {
		img, err := idx.Image(d.Digest)
		if err == nil {
			_, err = img.RawManifest()
		}
		return img, err
	}
	if !d.MediaType.IsIndex() {
		return nil, fmt.Errorf("unsupported image media type %q", d.MediaType)
	}
	nested, err := idx.ImageIndex(d.Digest)
	if err != nil {
		return nil, err
	}
	m, err := nested.IndexManifest()
	if err != nil {
		return nil, err
	}
	var kept []mutate.IndexAddendum
	var single cachedImage
	complete := true
	for _, child := range m.Manifests {
		add, err := cachedArtifact(nested, child)
		if errors.Is(err, os.ErrNotExist) {
			complete = false
			continue
		}
		if err != nil {
			return nil, err
		}
		h, err := add.Digest()
		if err != nil {
			return nil, err
		}
		if h != child.Digest {
			complete = false
		}
		single = add
		kept = append(kept, mutate.IndexAddendum{Add: add, Descriptor: v1.Descriptor{Platform: child.Platform, Annotations: child.Annotations}})
	}
	if complete {
		return nested, nil
	}
	if len(kept) == 0 {
		return nil, fmt.Errorf("no cached manifests in %s", d.Digest)
	}
	if len(kept) == 1 {
		return single, nil
	}
	return mutate.AppendManifests(empty.Index, kept...), nil
}
