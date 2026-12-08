package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	composecli "github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/distribution/reference"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"
)

const composeUsage = `Usage: %[1]s [OPTIONS] COMMAND

Commands:
  run      Run the services in the foreground, until they exit or are interrupted
  build    Build the images of the services that have a build section
  pull     Pull the images of the services
  images   List the images of the services
  config   Print the Compose file as it is used

Use '%[1]s COMMAND --help' for the options of a command.

Options:
`

// composeSource says where the project of a compose command comes from.
type composeSource struct {
	files, envFiles, profiles []string
	name, dir                 string
	warnings                  io.Writer // For what the loader has to say about the files.
}

func (cmd Command) compose(ctx context.Context, args []string) error {
	cmd.Name += " compose"
	f := pflag.NewFlagSet("compose", pflag.ContinueOnError)
	f.SetOutput(cmd.Stdout)
	// What follows the command belongs to it.
	f.SetInterspersed(false)
	source := composeSource{warnings: cmd.Stderr}
	f.StringArrayVarP(&source.files, "file", "f", nil, "Compose file (repeatable, default compose.yaml in this or a parent directory)")
	f.StringVarP(&source.name, "project-name", "p", "", "Project name (default the name of the directory)")
	f.StringVar(&source.dir, "project-directory", "", "Directory that relative paths start from (default that of the Compose file)")
	f.StringArrayVar(&source.envFiles, "env-file", nil, "File of variables for the Compose file (repeatable, default .env)")
	f.StringArrayVar(&source.profiles, "profile", nil, "Enable the services of a profile (repeatable)")
	f.Usage = func() {
		fmt.Fprintf(cmd.Stdout, composeUsage, cmd.Name)
		f.PrintDefaults()
	}
	if err := f.Parse(args); errors.Is(err, pflag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if f.NArg() == 0 || f.Arg(0) == "help" {
		f.Usage()
		return nil
	}
	rest := f.Args()[1:]
	switch f.Arg(0) {
	case "run":
		return cmd.composeRun(ctx, source, rest)
	case "build":
		return cmd.composeBuild(ctx, source, rest)
	case "pull":
		return cmd.composePull(ctx, source, rest)
	case "images":
		return cmd.composeImages(ctx, source, rest)
	case "config":
		return cmd.composeConfig(ctx, source, rest)
	case "up":
		return fmt.Errorf("unknown compose command %q, use %s run", f.Arg(0), cmd.Name)
	}
	return fmt.Errorf("unknown compose command %q, use run, build, pull, images or config", f.Arg(0))
}

// composeFlags starts the flags of one compose command.
func (cmd Command) composeFlags(command, usage string) *pflag.FlagSet {
	f := pflag.NewFlagSet(command, pflag.ContinueOnError)
	f.SetOutput(cmd.Stdout)
	f.Usage = func() {
		fmt.Fprintf(cmd.Stdout, "Usage: %s %s %s\n", cmd.Name, command, usage)
		f.PrintDefaults()
	}
	return f
}

// load reads the Compose files the way Docker Compose finds and merges them,
// with variables from the environment and the .env file. With services it
// keeps those and, if wanted, what they depend on.
func (s composeSource) load(ctx context.Context, services []string, dependencies bool) (*types.Project, error) {
	options, err := composecli.NewProjectOptions(s.files,
		composecli.WithWorkingDirectory(s.dir),
		composecli.WithOsEnv,
		composecli.WithEnvFiles(s.envFiles...),
		composecli.WithDotEnv,
		composecli.WithConfigFileEnv,
		composecli.WithDefaultConfigPath,
		// The project directory, known only now, may hold another .env file.
		composecli.WithEnvFiles(s.envFiles...),
		composecli.WithDotEnv,
		composecli.WithDefaultProfiles(s.profiles...),
		composecli.WithName(s.name),
	)
	if err != nil {
		return nil, err
	}
	// The loader warns through the standard logger, for example of a variable
	// that is not set. QuietLogs silences that logger for the virtual network,
	// which is not running yet.
	if s.warnings != nil {
		defer logrus.SetOutput(logrus.StandardLogger().Out)
		logrus.SetOutput(s.warnings)
	}
	project, err := options.LoadProject(ctx)
	if err != nil || len(services) == 0 {
		return project, err
	}
	// Naming a service enables it whatever its profile.
	if project, err = project.WithServicesEnabled(services...); err != nil {
		return nil, err
	}
	if dependencies {
		return project.WithSelectedServices(services)
	}
	return project.WithSelectedServices(services, types.IgnoreDependencies)
}

// serviceImage returns the name that the image of a service has in the store
// and the platform that the service runs, by default the host's. Like Docker
// Compose, it names what it builds for a service without an image after the
// project and the service.
func serviceImage(project *types.Project, s types.ServiceConfig) (string, v1.Platform, error) {
	image, err := localReference(cmp.Or(s.Image, project.Name+"-"+s.Name))
	if err != nil {
		return "", v1.Platform{}, fmt.Errorf("service %s: %w", s.Name, err)
	}
	platform, err := imagePlatform(cmp.Or(s.Platform, hostPlatform().String()))
	if err != nil {
		return "", v1.Platform{}, fmt.Errorf("service %s: %w", s.Name, err)
	}
	return image, platform, nil
}

// eitherPlatform reports whether a service runs the image's variant for the
// other platform where the image has none for the host's: whether it names
// no platform and is not built, which is for the host's.
func eitherPlatform(s types.ServiceConfig) bool { return s.Platform == "" && s.Build == nil }

type composeBuildOptions struct {
	noCache, pull bool
	args          []string  // NAME=VALUE, set after those of the Compose file.
	size          sizeFlags // Of the builder's guest.
}

// buildService builds the image of a service from its build section, with the
// options of the build command.
func (cmd Command) buildService(ctx context.Context, project *types.Project, s types.ServiceConfig, o composeBuildOptions) error {
	image, platform, err := serviceImage(project, s)
	if err != nil {
		return err
	}
	build := s.Build
	if ignored := unsupported(map[string]bool{
		"additional_contexts": len(build.AdditionalContexts) > 0, "secrets": len(build.Secrets) > 0, "ssh": len(build.SSH) > 0,
	}); ignored != "" {
		fmt.Fprintf(cmd.Stderr, "Service %s: the build ignores %s\n", s.Name, ignored)
	}
	args := []string{"--tag", image}
	for _, tag := range build.Tags {
		args = append(args, "--tag", tag)
	}
	var dockerfile io.Reader
	switch {
	case build.DockerfileInline != "":
		args, dockerfile = append(args, "--file", "-"), strings.NewReader(build.DockerfileInline)
	case build.Dockerfile != "":
		file := build.Dockerfile
		if !filepath.IsAbs(file) {
			file = filepath.Join(build.Context, file)
		}
		args = append(args, "--file", file)
	}
	for _, name := range slices.Sorted(maps.Keys(build.Args)) {
		// An argument without a value takes the one of the environment.
		value := build.Args[name]
		if value == nil {
			found, ok := project.Environment[name]
			if !ok {
				continue
			}
			value = &found
		}
		args = append(args, "--build-arg", name+"="+*value)
	}
	for _, arg := range o.args {
		args = append(args, "--build-arg", arg)
	}
	if build.Target != "" {
		args = append(args, "--target", build.Target)
	}
	if build.NoCache || o.noCache {
		args = append(args, "--no-cache")
	}
	if build.Pull || o.pull {
		args = append(args, "--pull")
	}
	if o.size.cpus != "" {
		args = append(args, "--cpus", o.size.cpus)
	}
	if o.size.memory != "" {
		args = append(args, "--memory", o.size.memory)
	}
	platforms := []string(build.Platforms)
	if len(platforms) == 0 {
		platforms = []string{platform.String()}
	}
	args = append(args, "--platform", strings.Join(platforms, ","), build.Context)
	b, err := parseBuild(args, dockerfile, io.Discard, cmd.Name)
	if err != nil {
		return fmt.Errorf("service %s: %w", s.Name, err)
	}
	fmt.Fprintf(cmd.Stderr, "Building %s for service %s\n", familiarImage(image), s.Name)
	return cmd.buildImage(ctx, b)
}

// unsupported joins the names of the settings that are in use.
func unsupported(used map[string]bool) string {
	var names []string
	for _, name := range slices.Sorted(maps.Keys(used)) {
		if used[name] {
			names = append(names, name)
		}
	}
	return strings.Join(names, ", ")
}

func (cmd Command) composeBuild(ctx context.Context, source composeSource, args []string) error {
	f := cmd.composeFlags("build", "[OPTIONS] [SERVICE...]")
	var o composeBuildOptions
	f.BoolVar(&o.noCache, "no-cache", false, "Build without cached layers")
	f.BoolVar(&o.pull, "pull", false, "Resolve base images from the registry")
	f.StringArrayVar(&o.args, "build-arg", nil, "Build argument NAME=VALUE for all services (repeatable)")
	o.size.add(f, "CPUs of the builder's guest, up to 16 (default half of the host's)", "Memory of the builder's guest, such as 8g (default 4g)")
	if err := f.Parse(args); errors.Is(err, pflag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if _, err := o.size.get(); err != nil {
		return err
	}
	project, err := source.load(ctx, f.Args(), false)
	if err != nil {
		return err
	}
	for _, name := range project.ServiceNames() {
		if s := project.Services[name]; s.Build != nil {
			if err := cmd.buildService(ctx, project, s, o); err != nil {
				return err
			}
		}
	}
	return nil
}

func (cmd Command) composePull(ctx context.Context, source composeSource, args []string) error {
	f := cmd.composeFlags("pull", "[OPTIONS] [SERVICE...]")
	quiet := f.BoolP("quiet", "q", false, "Pull without progress output")
	dependencies := f.Bool("include-deps", false, "Also pull what the named services depend on")
	buildable := f.Bool("ignore-buildable", false, "Skip the services that have a build section")
	failures := f.Bool("ignore-pull-failures", false, "Pull what can be pulled")
	if err := f.Parse(args); errors.Is(err, pflag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	project, err := source.load(ctx, f.Args(), *dependencies)
	if err != nil {
		return err
	}
	state, err := stateDir()
	if err != nil {
		return err
	}
	progress := cmd
	if *quiet {
		progress.Stderr = io.Discard
	}
	pulled := map[string]bool{}
	for _, name := range project.ServiceNames() {
		s := project.Services[name]
		// An image without a name is only ever built.
		if s.Image == "" || s.PullPolicy == types.PullPolicyNever || s.PullPolicy == types.PullPolicyBuild || (s.Build != nil && *buildable) {
			continue
		}
		image, platform, err := serviceImage(project, s)
		if err != nil {
			return err
		}
		key := image + " " + platform.String()
		if pulled[key] {
			continue
		}
		pulled[key] = true
		platforms := []v1.Platform{platform}
		if eitherPlatform(s) {
			platforms = append(platforms, otherPlatform(platform))
		}
		img, err := progress.pullImage(ctx, state, image, platforms...)
		if err != nil {
			// The image of a service that can be built need not be published.
			if ctx.Err() == nil && (*failures || s.Build != nil) {
				fmt.Fprintf(cmd.Stderr, "Service %s: %v\n", name, err)
				continue
			}
			return fmt.Errorf("service %s: %w", name, err)
		}
		if variant, other := otherVariant(img, platform); other {
			fmt.Fprintf(progress.Stderr, "Service %s: %s has no %s variant, pulled %s\n", name, familiarImage(image), platform.String(), variant.String())
		}
	}
	return nil
}

func (cmd Command) composeImages(ctx context.Context, source composeSource, args []string) error {
	f := cmd.composeFlags("images", "[OPTIONS] [SERVICE...]")
	quiet := f.BoolP("quiet", "q", false, "Only print the names of the images that are here")
	verbose := f.BoolP("verbose", "v", false, "Also print platforms, age and size")
	format := f.String("format", "table", "Output format (table or json)")
	if err := f.Parse(args); errors.Is(err, pflag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	project, err := source.load(ctx, f.Args(), false)
	if err != nil {
		return err
	}
	state, err := stateDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(state, "images")
	idx, err := openStore(dir)
	if err != nil {
		return err
	}
	catalog, err := idx.IndexManifest()
	if err != nil {
		return err
	}
	images := []imageInfo{}
	for _, name := range project.ServiceNames() {
		image, _, err := serviceImage(project, project.Services[name])
		if err != nil {
			return err
		}
		// An image that was neither pulled nor built yet has only its name.
		info := imageInfo{Name: image, Tag: "<none>", Reference: image}
		if d, err := findImage(catalog.Manifests, image); err == nil {
			if info, err = describeImage(dir, d); err != nil {
				return err
			}
		} else if ref, err := reference.ParseNormalizedNamed(image); err == nil {
			info.Name = reference.FamiliarName(ref)
			if tagged, ok := ref.(reference.Tagged); ok {
				info.Tag = tagged.Tag()
			}
		}
		info.Service = name
		images = append(images, info)
	}
	return writeImages(cmd.Stdout, images, *format, *quiet, *verbose)
}

func (cmd Command) composeConfig(ctx context.Context, source composeSource, args []string) error {
	f := cmd.composeFlags("config", "[OPTIONS] [SERVICE...]")
	services := f.Bool("services", false, "Print the names of the services, one per line")
	images := f.Bool("images", false, "Print the names of the images, one per line")
	quiet := f.BoolP("quiet", "q", false, "Only check the Compose file")
	format := f.String("format", "yaml", "Output format (yaml or json)")
	if err := f.Parse(args); errors.Is(err, pflag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	project, err := source.load(ctx, f.Args(), true)
	if err != nil || *quiet {
		return err
	}
	var text []byte
	switch {
	case *services || *images:
		for _, name := range project.ServiceNames() {
			line := name
			if *images {
				if line, _, err = serviceImage(project, project.Services[name]); err != nil {
					return err
				}
				line = familiarImage(line)
			}
			text = append(text, line+"\n"...)
		}
	case *format == "json":
		if text, err = project.MarshalJSON(); err == nil {
			text = append(text, '\n')
		}
	case *format == "yaml":
		text, err = project.MarshalYAML()
	default:
		err = fmt.Errorf("unsupported format %q, use yaml or json", *format)
	}
	if err != nil {
		return err
	}
	_, err = cmd.Stdout.Write(text)
	return err
}
