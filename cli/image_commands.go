package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	gocli "github.com/adrianliechti/go-cli"
	"github.com/distribution/reference"
	v1 "github.com/google/go-containerregistry/pkg/v1"
)

func (cmd Command) imageCommand() *gocli.Command {
	return &gocli.Command{
		Name: "image", Aliases: []string{"i"}, Category: "Images", Usage: "Manage images",
		Commands: []*gocli.Command{
			{
				Name: "list", Aliases: []string{"ls"}, Usage: "List local images",
				ValidateArgs: gocli.ExactArgs(0), Action: cmd.imageAction,
				Flags: []gocli.Flag{
					gocli.BoolFlag{Name: "quiet", Aliases: []string{"q"}, Usage: "Only print the image names"},
					gocli.BoolFlag{Name: "verbose", Aliases: []string{"v"}, Usage: "Also print platforms, age and size"},
					gocli.StringFlag{Name: "format", Value: "table", Usage: "Output format (table or json)"},
				},
			},
			{Name: "inspect", Usage: "Show images in JSON", ArgsUsage: "IMAGE [IMAGE...]", ValidateArgs: gocli.MinimumArgs(1), Action: cmd.imageAction},
			{
				Name: "pull", Usage: "Pull an image from a registry", ArgsUsage: "REFERENCE",
				ValidateArgs: gocli.ExactArgs(1), Action: cmd.imageAction,
				Flags: platformOptions("Platform to pull, default the host's, " + hostPlatform().String()),
			},
			{
				Name: "push", Usage: "Push an image to a registry", ArgsUsage: "REFERENCE",
				ValidateArgs: gocli.ExactArgs(1), Action: cmd.imageAction,
				Flags: platformOptions("Push only this platform, default all that are here"),
			},
			{Name: "tag", Usage: "Give an image another name", ArgsUsage: "SOURCE TARGET", ValidateArgs: gocli.ExactArgs(2), Action: cmd.imageAction},
			{
				Name: "delete", Aliases: []string{"rm"}, Usage: "Delete images", ArgsUsage: "[IMAGE...]", Action: cmd.imageAction,
				Flags: []gocli.Flag{
					gocli.BoolFlag{Name: "all", Aliases: []string{"a"}, Usage: "Delete all images"},
					gocli.BoolFlag{Name: "force", Aliases: []string{"f"}, Usage: "Ignore images that are not found"},
				},
			},
			{
				Name: "save", Usage: "Save images to a tar archive", ArgsUsage: "REFERENCE [REFERENCE...]",
				ValidateArgs: gocli.MinimumArgs(1), Action: cmd.imageAction,
				Flags: []gocli.Flag{gocli.StringFlag{Name: "output", Aliases: []string{"o"}, Value: "-", Usage: "Archive output file (default stdout)", HideDefault: true}},
			},
			{
				Name: "load", Usage: "Load images from a tar archive", ValidateArgs: gocli.ExactArgs(0), Action: cmd.imageAction,
				Flags: []gocli.Flag{gocli.StringFlag{Name: "input", Aliases: []string{"i"}, Value: "-", Usage: "Archive input file (default stdin)", HideDefault: true}},
			},
		},
	}
}

func (cmd Command) imageAction(ctx context.Context, f *gocli.Command) error {
	state, err := stateDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(state, "images")
	switch f.Name {
	case "list":
		images, err := listImages(dir)
		if err != nil {
			return err
		}
		return writeImages(cmd.Stdout, images, f.String("format"), f.Bool("quiet"), f.Bool("verbose"))
	case "inspect":
		return cmd.inspectImages(dir, f.Args())
	case "pull":
		platform := platformFrom(f)
		p, err := platform.get(hostPlatform().String())
		if err != nil {
			return err
		}
		ref, err := reference.ParseDockerRef(f.Args().First())
		if err != nil {
			return err
		}
		// An image without a variant for the host's platform has its
		// other, which runs as well, if slower.
		platforms := []v1.Platform{*p}
		if !platform.chosen() {
			platforms = append(platforms, otherPlatform(*p))
		}
		img, err := cmd.pullImage(ctx, state, ref.String(), platforms...)
		if err != nil {
			return err
		}
		if variant, other := otherVariant(img, *p); other {
			fmt.Fprintf(cmd.Stderr, "%s has no %s variant, pulled %s\n", familiarImage(ref.String()), p.String(), variant.String())
		}
		return nil
	case "push":
		platform := platformFrom(f)
		p, err := platform.get("")
		if err != nil {
			return err
		}
		tag, err := imageTag(f.Args().First())
		if err != nil {
			return err
		}
		return cmd.pushSaved(ctx, state, tag, p)
	case "tag":
		raw, err := localReference(f.Args().First())
		if err != nil {
			return err
		}
		target, err := imageTag(f.Args().Get(1))
		if err != nil {
			return err
		}
		idx, err := openStore(dir)
		if err != nil {
			return err
		}
		m, err := idx.IndexManifest()
		if err != nil {
			return err
		}
		d, err := findImage(m.Manifests, raw)
		if err != nil {
			return err
		}
		_, err = saveLayout(ctx, dir, "", []v1.Descriptor{namedDescriptor(d, target)})
		return err
	case "delete":
		if f.Bool("all") == f.Args().Present() {
			return errors.New("specify either images or --all")
		}
		return cmd.removeImages(ctx, state, f.Args(), f.Bool("all"), f.Bool("force"))
	case "save":
		return cmd.saveImages(ctx, dir, f.String("output"), f.Args())
	case "load":
		return cmd.loadImages(ctx, dir, f.String("input"))
	}
	return fmt.Errorf("unknown image command %q", f.Name)
}
