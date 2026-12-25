package cli

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	gocli "github.com/adrianliechti/go-cli"
	composecli "github.com/compose-spec/compose-go/v2/cli"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/distribution/reference"
	v1 "github.com/google/go-containerregistry/pkg/v1"
)

// composeSource says where the project of a compose command comes from.
type composeSource struct {
	files, envFiles, profiles []string
	name, dir                 string
}

func (cmd Command) composeCommand() *gocli.Command {
	cmd.Name += " compose"
	return &gocli.Command{
		Name: "compose", Category: "Containers", Usage: "Run the services of a Compose file",
		// The project options precede the subcommand. Later options belong to the service operation.
		Flags: []gocli.Flag{
			gocli.StringSliceFlag{Name: "file", Aliases: []string{"f"}, NoSplit: true, Local: true, Usage: "Compose file (repeatable, default compose.yaml in this or a parent directory)"},
			gocli.StringFlag{Name: "project-name", Aliases: []string{"p"}, Local: true, Usage: "Project name (default the name of the directory)"},
			gocli.StringFlag{Name: "project-directory", Local: true, Usage: "Directory that relative paths start from (default that of the Compose file)"},
			gocli.StringSliceFlag{Name: "env-file", NoSplit: true, Local: true, Usage: "File of variables for the Compose file (repeatable, default .env)"},
			gocli.StringSliceFlag{Name: "profile", NoSplit: true, Local: true, Usage: "Enable the services of a profile (repeatable)"},
		},
		Commands: []*gocli.Command{
			{
				Name: "run", Usage: "Run the services in the foreground until they exit or are interrupted", ArgsUsage: "[SERVICE...]",
				Flags: []gocli.Flag{
					gocli.BoolFlag{Name: "build", Usage: "Build the images of the services again before starting them"},
					gocli.BoolFlag{Name: "no-build", Usage: "Do not build an image that is missing"},
					gocli.StringFlag{Name: "pull", Usage: "When to pull the images, for all services (always, missing or never)"},
					gocli.BoolFlag{Name: "no-deps", Usage: "Do not start what the named services depend on"},
					gocli.BoolFlag{Name: "abort-on-container-exit", Usage: "Stop all services when one of them exits"},
					gocli.StringFlag{Name: "exit-code-from", Usage: "Stop all services when this one exits, and exit with its status"},
					gocli.IntFlag{Name: "timeout", Aliases: []string{"t"}, Value: 10, Usage: "Seconds that a service has to stop before it is ended"},
					gocli.BoolFlag{Name: "quiet-pull", Usage: "Pull without progress output"},
					gocli.BoolFlag{Name: "no-log-prefix", Usage: "Print the output without the name of its service"},
					gocli.BoolFlag{Name: "no-color", Usage: "Print the names of the services without color"},
				},
				Action: cmd.composeRun,
			},
			{
				Name: "build", Usage: "Build the images of the services that have a build section", ArgsUsage: "[SERVICE...]",
				Flags: []gocli.Flag{
					gocli.BoolFlag{Name: "no-cache", Usage: "Build without cached layers"},
					gocli.BoolFlag{Name: "pull", Usage: "Resolve base images from the registry"},
					gocli.StringSliceFlag{Name: "build-arg", NoSplit: true, Usage: "Build argument NAME=VALUE for all services (repeatable)"},
					builderCPUFlag, builderMemoryFlag,
				},
				Action: cmd.composeBuild,
			},
			{
				Name: "pull", Usage: "Pull the images of the services", ArgsUsage: "[SERVICE...]",
				Flags: []gocli.Flag{
					gocli.BoolFlag{Name: "quiet", Aliases: []string{"q"}, Usage: "Pull without progress output"},
					gocli.BoolFlag{Name: "include-deps", Usage: "Also pull what the named services depend on"},
					gocli.BoolFlag{Name: "ignore-buildable", Usage: "Skip the services that have a build section"},
					gocli.BoolFlag{Name: "ignore-pull-failures", Usage: "Pull what can be pulled"},
				},
				Action: cmd.composePull,
			},
			{
				Name: "images", Usage: "List the images of the services", ArgsUsage: "[SERVICE...]",
				Flags: []gocli.Flag{
					gocli.BoolFlag{Name: "quiet", Aliases: []string{"q"}, Usage: "Only print the names of the images that are here"},
					gocli.BoolFlag{Name: "verbose", Aliases: []string{"v"}, Usage: "Also print platforms, age and size"},
					gocli.StringFlag{Name: "format", Value: "table", Usage: "Output format (table or json)"},
				},
				Action: cmd.composeImages,
			},
			{
				Name: "config", Usage: "Print the Compose file as it is used", ArgsUsage: "[SERVICE...]",
				Flags: []gocli.Flag{
					gocli.BoolFlag{Name: "services", Usage: "Print the names of the services, one per line"},
					gocli.BoolFlag{Name: "images", Usage: "Print the names of the images, one per line"},
					gocli.BoolFlag{Name: "quiet", Aliases: []string{"q"}, Usage: "Only check the Compose file"},
					gocli.StringFlag{Name: "format", Value: "yaml", Usage: "Output format (yaml or json)"},
				},
				Action: cmd.composeConfig,
			},
		},
	}
}

func sourceFrom(cmd *gocli.Command) composeSource {
	parent := cmd.Lineage()[1]
	return composeSource{
		files: parent.StringSlice("file"), envFiles: parent.StringSlice("env-file"), profiles: parent.StringSlice("profile"),
		name: parent.String("project-name"), dir: parent.String("project-directory"),
	}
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

func (cmd Command) composeBuild(ctx context.Context, f *gocli.Command) error {
	source := sourceFrom(f)
	o := composeBuildOptions{noCache: f.Bool("no-cache"), pull: f.Bool("pull"), args: f.StringSlice("build-arg"), size: sizeFrom(f)}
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

func (cmd Command) composePull(ctx context.Context, f *gocli.Command) error {
	source := sourceFrom(f)
	project, err := source.load(ctx, f.Args(), f.Bool("include-deps"))
	if err != nil {
		return err
	}
	state, err := stateDir()
	if err != nil {
		return err
	}
	progress := cmd
	if f.Bool("quiet") {
		progress.Stderr = io.Discard
	}
	pulled := map[string]bool{}
	for _, name := range project.ServiceNames() {
		s := project.Services[name]
		// An image without a name is only ever built.
		if s.Image == "" || s.PullPolicy == types.PullPolicyNever || s.PullPolicy == types.PullPolicyBuild || (s.Build != nil && f.Bool("ignore-buildable")) {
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
			if ctx.Err() == nil && (f.Bool("ignore-pull-failures") || s.Build != nil) {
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

func (cmd Command) composeImages(ctx context.Context, f *gocli.Command) error {
	source := sourceFrom(f)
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
	return writeImages(cmd.Stdout, images, f.String("format"), f.Bool("quiet"), f.Bool("verbose"))
}

func (cmd Command) composeConfig(ctx context.Context, f *gocli.Command) error {
	source := sourceFrom(f)
	format := f.String("format")
	project, err := source.load(ctx, f.Args(), true)
	if err != nil || f.Bool("quiet") {
		return err
	}
	var text []byte
	switch {
	case f.Bool("services") || f.Bool("images"):
		for _, name := range project.ServiceNames() {
			line := name
			if f.Bool("images") {
				if line, _, err = serviceImage(project, project.Services[name]); err != nil {
					return err
				}
				line = familiarImage(line)
			}
			text = append(text, line+"\n"...)
		}
	case format == "json":
		if text, err = project.MarshalJSON(); err == nil {
			text = append(text, '\n')
		}
	case format == "yaml":
		text, err = project.MarshalYAML()
	default:
		err = fmt.Errorf("unsupported format %q, use yaml or json", format)
	}
	if err != nil {
		return err
	}
	_, err = cmd.Stdout.Write(text)
	return err
}
