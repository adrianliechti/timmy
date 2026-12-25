package cli

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	gocli "github.com/adrianliechti/go-cli"
	"github.com/adrianliechti/roomette"
	"github.com/distribution/reference"
)

type job struct {
	ContextDir string
	Dockerfile []byte
	Ignore     *[]byte
	Build      []string
	LegacyTag  string
	// NoHostCertificates keeps the host's certificate authorities out of
	// RUN steps. BuildKit trusts them still.
	NoHostCertificates bool
	Disk               string
	Result             string
	Size               guestSize // The builder's CPUs and memory, where not the default.
}

type buildOptions struct {
	job
	tags   []string
	push   bool
	load   bool
	output string
}

func imageTag(raw string) (string, error) {
	ref, err := reference.ParseNormalizedNamed(raw)
	if err != nil {
		return "", fmt.Errorf("invalid image tag %q: %w", raw, err)
	}
	if _, digest := ref.(reference.Digested); digest {
		return "", fmt.Errorf("use a tag for %q, which includes a digest", raw)
	}
	return reference.TagNameOnly(ref).String(), nil
}

func (cmd Command) buildCommand() *gocli.Command {
	return &gocli.Command{
		Name: "build", Category: "Images", Usage: "Build an image from a Dockerfile", ArgsUsage: "[CONTEXT]",
		Flags: []gocli.Flag{
			builderCPUFlag, builderMemoryFlag,
			gocli.StringSliceFlag{Name: "tag", Aliases: []string{"t"}, NoSplit: true, Usage: "Image name, optionally with a tag (repeatable)"},
			gocli.StringFlag{Name: "file", Aliases: []string{"f"}, Usage: "Dockerfile path, or - for stdin (default CONTEXT/Dockerfile)"},
			gocli.StringSliceFlag{Name: "build-arg", NoSplit: true, Usage: "Build argument NAME[=VALUE] (repeatable)"},
			gocli.StringFlag{Name: "target", Usage: "Build up to the named Dockerfile stage"},
			gocli.Option[csvList]{Name: "platform", Usage: "Target platforms (linux/arm64, linux/amd64), default the host's, " + hostPlatform().String()},
			gocli.StringSliceFlag{Name: "arch", Aliases: []string{"a"}, NoSplit: true, Usage: "Target architecture alone (arm64 or amd64, repeatable)"},
			gocli.StringFlag{Name: "builder", Value: "roomette", Hidden: true, Usage: "BuildKit worker in the Roomette guest"},
			gocli.StringFlag{Name: "output", Aliases: []string{"o"}, Usage: "Export an OCI archive, e.g. type=oci,dest=image.tar"},
			gocli.BoolFlag{Name: "load", Usage: "Import the finished archive into a host Docker engine"},
			gocli.BoolFlag{Name: "no-cache", Usage: "Build without cached layers"},
			gocli.BoolFlag{Name: "pull", Usage: "Resolve base images from the registry"},
			gocli.BoolFlag{Name: "no-host-certificates", Usage: "Keep the host's certificate authorities out of RUN steps"},
			gocli.BoolFlag{Name: "push", Usage: "Push every supplied tag after a successful build"},
		},
		Action: func(ctx context.Context, f *gocli.Command) error {
			b, err := buildOptionsFrom(f, f.Reader)
			if err != nil {
				return err
			}
			return cmd.buildImage(ctx, b)
		},
	}
}

// Compose feeds its generated build arguments to the same parser, with an
// optional inline Dockerfile in place of the process input.
func parseBuild(args []string, stdin io.Reader, help io.Writer, name string) (buildOptions, error) {
	cmd, err := (Command{Name: name, Stdout: help}).app().Parse(append([]string{"build"}, args...))
	if err != nil {
		return buildOptions{}, err
	}
	return buildOptionsFrom(cmd, stdin)
}

func buildOptionsFrom(f *gocli.Command, stdin io.Reader) (buildOptions, error) {
	b := buildOptions{
		push:               f.Bool("push"),
		load:               f.Bool("load"),
		NoHostCertificates: f.Bool("no-host-certificates"),
	}
	tags := f.StringSlice("tag")
	file := f.String("file")
	platforms := f.StringSlice("platform")
	if f.NArg() > 1 {
		return b, errors.New("build takes one local context directory, by default the current one")
	}
	context := "."
	if f.NArg() == 1 {
		context = f.Args().First()
	}
	if builder := f.String("builder"); builder != "roomette" {
		return b, fmt.Errorf("unknown builder %q (available builder: roomette)", builder)
	}
	var err error
	if b.Size, err = sizeFrom(f).get(); err != nil {
		return b, err
	}
	if b.push && len(tags) == 0 {
		return b, errors.New("--push requires at least one --tag")
	}
	b.ContextDir, err = filepath.Abs(context)
	if err != nil {
		return b, err
	}
	info, err := os.Stat(b.ContextDir)
	if err != nil {
		return b, err
	}
	if !info.IsDir() {
		return b, fmt.Errorf("context %q must be a directory", context)
	}
	if file == "" {
		// A context without a Dockerfile may name the same file Containerfile.
		if _, err := os.Stat(filepath.Join(b.ContextDir, "Dockerfile")); os.IsNotExist(err) {
			if other := filepath.Join(b.ContextDir, "Containerfile"); fileExists(other) {
				file = other
			}
		}
	}
	for _, t := range tags {
		tag, err := imageTag(t)
		if err != nil {
			return b, err
		}
		if !slices.Contains(b.tags, tag) {
			b.tags = append(b.tags, tag)
		}
	}
	if output := f.String("output"); output != "" {
		b.output, err = archiveDest(output)
		if err != nil {
			return b, err
		}
	}
	var wanted []string
	for _, arch := range f.StringSlice("arch") {
		platforms = append(platforms, "linux/"+arch)
	}
	for _, p := range platforms {
		if p == "linux/arm64/v8" {
			p = "linux/arm64"
		}
		if p != "linux/arm64" && p != "linux/amd64" {
			return b, fmt.Errorf("unsupported platform %q; choose linux/arm64 or linux/amd64", p)
		}
		if !slices.Contains(wanted, p) {
			wanted = append(wanted, p)
		}
	}
	if len(wanted) == 0 {
		wanted = []string{hostPlatform().String()}
	}
	dockerfileDir := "/run/timmy-context"
	if file != "" {
		dockerfileDir = "/run/timmy-dockerfile"
		if file == "-" {
			b.Dockerfile, err = io.ReadAll(stdin)
		} else {
			b.Dockerfile, err = os.ReadFile(file)
			if err == nil {
				var ignore []byte
				ignore, err = os.ReadFile(file + ".dockerignore")
				if os.IsNotExist(err) {
					err = nil
				} else if err == nil {
					b.Ignore = &ignore
				}
			}
		}
		if err != nil {
			return b, err
		}
		if len(b.Dockerfile) == 0 {
			return b, errors.New("Dockerfile is empty")
		}
	}
	b.Build = []string{"build", "--frontend", "dockerfile.v0", "--progress", "plain", "--local", "context=/run/timmy-context", "--local", "dockerfile=" + dockerfileDir, "--opt", "platform=" + strings.Join(wanted, ",")}
	// The host's proxy servers, for RUN instructions: BuildKit's predefined
	// arguments, which images do not keep. A --build-arg of the same name
	// comes later and wins.
	for _, kv := range roomette.Proxies(os.Environ()) {
		b.Build = append(b.Build, "--opt", "build-arg:"+kv)
	}
	for _, arg := range f.StringSlice("build-arg") {
		key, _, hasValue := strings.Cut(arg, "=")
		if key == "" {
			return b, errors.New("--build-arg requires a name")
		}
		if !hasValue {
			value, set := os.LookupEnv(key)
			if !set {
				continue
			}
			arg = key + "=" + value
		}
		b.Build = append(b.Build, "--opt", "build-arg:"+arg)
	}
	if target := f.String("target"); target != "" {
		b.Build = append(b.Build, "--opt", "target="+target)
	}
	if f.Bool("no-cache") {
		b.Build = append(b.Build, "--no-cache")
	}
	if f.Bool("pull") {
		b.Build = append(b.Build, "--opt", "image-resolve-mode=pull")
	}
	// buildctl parses the exporter options as CSV, including the comma-separated tag list.
	fields := []string{"type=oci", "tar=false", "dest=/run/timmy-result"}
	if len(b.tags) > 0 {
		fields = append(fields, "name="+strings.Join(b.tags, ","))
	}
	var out strings.Builder
	w := csv.NewWriter(&out)
	if err := w.Write(fields); err != nil {
		return b, err
	}
	w.Flush()
	b.Build = append(b.Build, "--output", strings.TrimSuffix(out.String(), "\n"))
	return b, w.Error()
}

func archiveDest(s string) (string, error) {
	fields, err := csv.NewReader(strings.NewReader(s)).Read()
	if err != nil {
		return "", err
	}
	format, dest := "", ""
	for _, v := range fields {
		k, val, ok := strings.Cut(v, "=")
		switch {
		case ok && k == "type":
			format = val
		case ok && k == "dest":
			dest = val
		default:
			return "", fmt.Errorf("unsupported output option %q", v)
		}
	}
	if format != "oci" || dest == "" || dest == "-" {
		return "", errors.New("--output expects type=oci,dest=FILE")
	}
	return filepath.Abs(dest)
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}
