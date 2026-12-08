package cli

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/distribution/reference"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/spf13/pflag"
)

const imageUsage = `Usage: %[1]s COMMAND

Commands:
  list, ls     List local images
  inspect      Show images in JSON
  pull         Pull an image from a registry
  push         Push an image to a registry
  tag          Give an image another name
  delete, rm   Delete images
  save         Save images to a tar archive
  load         Load images from a tar archive

Use '%[1]s COMMAND --help' for options.`

// imageCommand runs a command on the local image store.
func (cmd Command) imageCommand(ctx context.Context, args []string) error {
	cmd.Name += " image"
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" || args[0] == "help" {
		fmt.Fprintf(cmd.Stdout, imageUsage+"\n", cmd.Name)
		return nil
	}
	command := args[0]
	switch command {
	case "ls":
		command = "list"
	case "rm":
		command = "delete"
	}
	f := pflag.NewFlagSet(command, pflag.ContinueOnError)
	f.SetOutput(cmd.Stdout)
	var usage, file, format string
	var all, force, quiet, verbose bool
	var platform platformFlags
	switch command {
	case "list":
		usage = "[OPTIONS]"
		f.BoolVarP(&quiet, "quiet", "q", false, "Only print the image names")
		f.BoolVarP(&verbose, "verbose", "v", false, "Also print platforms, age and size")
		f.StringVar(&format, "format", "table", "Output format (table or json)")
	case "inspect":
		usage = "IMAGE [IMAGE...]"
	case "pull":
		usage = "[OPTIONS] REFERENCE"
		platform.add(f, "Platform to pull, default the host's, "+hostPlatform().String())
	case "push":
		usage = "[OPTIONS] REFERENCE"
		platform.add(f, "Push only this platform, default all that are here")
	case "tag":
		usage = "SOURCE TARGET"
	case "delete":
		usage = "[OPTIONS] [IMAGE...]"
		f.BoolVarP(&all, "all", "a", false, "Delete all images")
		f.BoolVarP(&force, "force", "f", false, "Ignore images that are not found")
	case "save":
		usage = "[OPTIONS] REFERENCE [REFERENCE...]"
		f.StringVarP(&file, "output", "o", "-", "Archive output file (default stdout)")
	case "load":
		usage = "[OPTIONS]"
		f.StringVarP(&file, "input", "i", "-", "Archive input file (default stdin)")
	default:
		return fmt.Errorf("unknown image command %q\n%s", args[0], fmt.Sprintf(imageUsage, cmd.Name))
	}
	f.Usage = func() {
		fmt.Fprintf(cmd.Stdout, "Usage: %s %s %s\n", cmd.Name, command, usage)
		f.PrintDefaults()
	}
	if err := f.Parse(args[1:]); errors.Is(err, pflag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	state, err := stateDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(state, "images")
	switch command {
	case "list":
		if f.NArg() == 0 {
			images, err := listImages(dir)
			if err != nil {
				return err
			}
			return writeImages(cmd.Stdout, images, format, quiet, verbose)
		}
	case "inspect":
		if f.NArg() > 0 {
			return cmd.inspectImages(dir, f.Args())
		}
	case "pull":
		if f.NArg() == 1 {
			p, err := platform.get(hostPlatform().String())
			if err != nil {
				return err
			}
			ref, err := reference.ParseDockerRef(f.Arg(0))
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
		}
	case "push":
		if f.NArg() == 1 {
			p, err := platform.get("")
			if err != nil {
				return err
			}
			tag, err := imageTag(f.Arg(0))
			if err != nil {
				return err
			}
			return cmd.pushSaved(ctx, state, tag, p)
		}
	case "tag":
		if f.NArg() == 2 {
			raw, err := localReference(f.Arg(0))
			if err != nil {
				return err
			}
			target, err := imageTag(f.Arg(1))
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
		}
	case "delete":
		if all != (f.NArg() > 0) {
			return cmd.removeImages(ctx, state, f.Args(), all, force)
		}
	case "save":
		if f.NArg() > 0 {
			return cmd.saveImages(ctx, dir, file, f.Args())
		}
	case "load":
		if f.NArg() == 0 {
			return cmd.loadImages(ctx, dir, file)
		}
	}
	return fmt.Errorf("usage: %s %s %s", cmd.Name, command, usage)
}
