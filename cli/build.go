package cli

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/adrianliechti/roomette"
	"github.com/distribution/reference"
	"github.com/spf13/pflag"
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

func parseBuild(args []string, stdin io.Reader, help io.Writer, name string) (buildOptions, error) {
	var b buildOptions
	f := pflag.NewFlagSet("build", pflag.ContinueOnError)
	f.SetOutput(help)
	tags := f.StringArrayP("tag", "t", nil, "Image name, optionally with a tag (repeatable)")
	file := f.StringP("file", "f", "", "Dockerfile path, or - for stdin (default CONTEXT/Dockerfile)")
	buildArgs := f.StringArray("build-arg", nil, "Build argument NAME[=VALUE] (repeatable)")
	target := f.String("target", "", "Build up to the named Dockerfile stage")
	platforms := f.StringSlice("platform", nil, "Target platforms (linux/arm64, linux/amd64), default the host's, "+hostPlatform().String())
	archs := f.StringArrayP("arch", "a", nil, "Target architecture alone (arm64 or amd64, repeatable)")
	builder := f.String("builder", "roomette", "BuildKit worker in the Roomette guest")
	var size sizeFlags
	size.add(f, "CPUs of the builder's guest, up to 16 (default half of the host's)", "Memory of the builder's guest, such as 8g (default 4g)")
	output := f.StringP("output", "o", "", "Export an OCI archive, e.g. type=oci,dest=image.tar")
	f.BoolVar(&b.load, "load", false, "Import the finished archive into a host Docker engine")
	noCache := f.Bool("no-cache", false, "Build without cached layers")
	pull := f.Bool("pull", false, "Resolve base images from the registry")
	f.BoolVar(&b.NoHostCertificates, "no-host-certificates", false, "Keep the host's certificate authorities out of RUN steps")
	f.BoolVar(&b.push, "push", false, "Push every supplied tag after a successful build")
	// For scripts written for docker buildx. Its one value is the default.
	_ = f.MarkHidden("builder")
	f.Usage = func() { fmt.Fprintf(help, "Usage: %s build [OPTIONS] [CONTEXT]\n", name); f.PrintDefaults() }
	if err := f.Parse(args); err != nil {
		return b, err
	}
	if f.NArg() > 1 {
		return b, errors.New("build takes one local context directory, by default the current one")
	}
	context := "."
	if f.NArg() == 1 {
		context = f.Arg(0)
	}
	if *builder != "roomette" {
		return b, fmt.Errorf("unknown builder %q (available builder: roomette)", *builder)
	}
	var err error
	if b.Size, err = size.get(); err != nil {
		return b, err
	}
	if b.push && len(*tags) == 0 {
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
	if *file == "" {
		// A context without a Dockerfile may name the same file Containerfile.
		if _, err := os.Stat(filepath.Join(b.ContextDir, "Dockerfile")); os.IsNotExist(err) {
			if other := filepath.Join(b.ContextDir, "Containerfile"); fileExists(other) {
				*file = other
			}
		}
	}
	for _, t := range *tags {
		tag, err := imageTag(t)
		if err != nil {
			return b, err
		}
		if !slices.Contains(b.tags, tag) {
			b.tags = append(b.tags, tag)
		}
	}
	if *output != "" {
		b.output, err = archiveDest(*output)
		if err != nil {
			return b, err
		}
	}
	var wanted []string
	for _, arch := range *archs {
		*platforms = append(*platforms, "linux/"+arch)
	}
	for _, p := range *platforms {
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
	if *file != "" {
		dockerfileDir = "/run/timmy-dockerfile"
		if *file == "-" {
			b.Dockerfile, err = io.ReadAll(stdin)
		} else {
			b.Dockerfile, err = os.ReadFile(*file)
			if err == nil {
				var ignore []byte
				ignore, err = os.ReadFile(*file + ".dockerignore")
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
	for _, arg := range *buildArgs {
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
	if *target != "" {
		b.Build = append(b.Build, "--opt", "target="+*target)
	}
	if *noCache {
		b.Build = append(b.Build, "--no-cache")
	}
	if *pull {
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
