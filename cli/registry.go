package cli

import (
	"context"
	"fmt"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
)

func (cmd Command) pushArchive(ctx context.Context, archive string, tags []string) error {
	image, err := tarball.ImageFromPath(archive, nil)
	if err != nil {
		return fmt.Errorf("open exported image: %w", err)
	}
	digest, err := image.Digest()
	if err != nil {
		return fmt.Errorf("read image manifest: %w", err)
	}
	return cmd.pushTags(ctx, image, digest, tags)
}

func (cmd Command) pushResult(ctx context.Context, idx v1.ImageIndex, desc v1.Descriptor, tags []string) error {
	var err error
	var artifact remote.Taggable
	switch {
	case desc.MediaType.IsIndex():
		artifact, err = idx.ImageIndex(desc.Digest)
	case desc.MediaType.IsImage():
		artifact, err = idx.Image(desc.Digest)
	default:
		return fmt.Errorf("unexpected BuildKit result media type %q", desc.MediaType)
	}
	if err != nil {
		return err
	}
	return cmd.pushTags(ctx, artifact, desc.Digest, tags)
}

func (cmd Command) pushTags(ctx context.Context, artifact remote.Taggable, digest v1.Hash, tags []string) error {
	for _, tag := range tags {
		ref, err := name.NewTag(tag)
		if err != nil {
			return err
		}
		fmt.Fprintln(cmd.Stderr, "Pushing", tag)
		if err := remote.Push(ref, artifact, remote.WithContext(ctx), remote.WithAuthFromKeychain(cmd.registryKeychain())); err != nil {
			return fmt.Errorf("push %s: %w", tag, err)
		}
		fmt.Fprintf(cmd.Stdout, "%s@%s\n", ref.Context().Name(), digest)
	}
	return nil
}
