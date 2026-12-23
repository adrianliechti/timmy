package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/adrianliechti/roomette"
	"github.com/compose-spec/compose-go/v2/types"
	"github.com/docker/go-units"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/spf13/pflag"
)

type composeRunOptions struct {
	build, noBuild, noDeps, abort, quietPull bool
	pull, exitCodeFrom                       string
	grace                                    *time.Duration // For every service, in place of its own.
}

// composeRun runs the services of a project, each in a guest of its own, until
// all of them have exited or the context ends.
func (cmd Command) composeRun(ctx context.Context, source composeSource, args []string) error {
	f := cmd.composeFlags("run", "[OPTIONS] [SERVICE...]")
	var o composeRunOptions
	f.BoolVar(&o.build, "build", false, "Build the images of the services again before starting them")
	f.BoolVar(&o.noBuild, "no-build", false, "Do not build an image that is missing")
	f.StringVar(&o.pull, "pull", "", "When to pull the images, for all services (always, missing or never)")
	f.BoolVar(&o.noDeps, "no-deps", false, "Do not start what the named services depend on")
	f.BoolVar(&o.abort, "abort-on-container-exit", false, "Stop all services when one of them exits")
	f.StringVar(&o.exitCodeFrom, "exit-code-from", "", "Stop all services when this one exits, and exit with its status")
	timeout := f.IntP("timeout", "t", 10, "Seconds that a service has to stop before it is ended")
	f.BoolVar(&o.quietPull, "quiet-pull", false, "Pull without progress output")
	noPrefix := f.Bool("no-log-prefix", false, "Print the output without the name of its service")
	noColor := f.Bool("no-color", false, "Print the names of the services without color")
	if err := f.Parse(args); errors.Is(err, pflag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	switch {
	case o.build && o.noBuild:
		return errors.New("choose --build or --no-build")
	case !slices.Contains([]string{"", "always", "missing", "never"}, o.pull):
		return fmt.Errorf("invalid --pull policy %q", o.pull)
	case *timeout < 0:
		return errors.New("--timeout cannot be negative")
	}
	if f.Changed("timeout") {
		grace := time.Duration(*timeout) * time.Second
		o.grace = &grace
	}
	project, err := source.load(ctx, f.Args(), !o.noDeps)
	if err != nil {
		return err
	}
	if len(project.Services) == 0 {
		return errors.New("the project has no service to run")
	}
	if _, ok := project.Services[o.exitCodeFrom]; !ok && o.exitCodeFrom != "" {
		return fmt.Errorf("no service %q for --exit-code-from", o.exitCodeFrom)
	}
	state, err := stateDir()
	if err != nil {
		return err
	}
	if err = os.MkdirAll(state, 0700); err != nil {
		return err
	}

	run := &serviceRun{options: o, services: map[string]*service{}}
	run.start = func(ctx context.Context, s *service, o runOptions) error { return s.out.runContainer(ctx, o) }
	run.log = &serviceLog{stdout: cmd.Stdout, stderr: cmd.Stderr, prefix: !*noPrefix}
	if !*noColor && os.Getenv("NO_COLOR") == "" && hostTerminal(cmd.Stdin, cmd.Stdout, false) != nil {
		if restore, err := enableTerminalOutput(cmd.Stdout); err == nil {
			defer restore()
			run.log.color = true
		}
	}
	for _, name := range project.ServiceNames() {
		run.log.width = max(run.log.width, len(name))
	}
	// Have every image before the first service starts.
	for i, name := range project.ServiceNames() {
		s := &service{config: project.Services[name], started: make(chan struct{}), done: make(chan struct{})}
		image, platform, err := serviceImage(project, s.config)
		if err != nil {
			return err
		}
		img, err := cmd.ensureImage(ctx, state, project, s.config, o)
		if err != nil {
			return fmt.Errorf("service %s: %w", name, err)
		}
		if variant, other := otherVariant(img, platform); other {
			fmt.Fprintf(cmd.Stderr, "Service %s: %s has no %s variant, running %s\n", name, familiarImage(image), platform.String(), variant.String())
			platform = variant
		}
		var warnings []string
		if s.options, warnings, err = serviceOptions(project, s.config, image, platform); err != nil {
			return fmt.Errorf("service %s: %w", name, err)
		}
		for _, warning := range warnings {
			fmt.Fprintf(cmd.Stderr, "Service %s: %s\n", name, warning)
		}
		s.options.stopGrace = 10 * time.Second
		if o.grace != nil {
			s.options.stopGrace = *o.grace
		} else if s.config.StopGracePeriod != nil {
			s.options.stopGrace = time.Duration(*s.config.StopGracePeriod)
		}
		for j, port := range s.options.ports {
			// A port that is published without a host port gets a free one.
			ip, number, _ := net.SplitHostPort(port.address)
			if number != "0" {
				continue
			}
			if port.address, err = freeAddress(port.protocol, ip); err != nil {
				return err
			}
			s.options.ports[j] = port
			fmt.Fprintf(cmd.Stderr, "Service %s: port %d/%s is published at %s\n", name, port.guest, port.protocol, port.address)
		}
		s.out = Command{Name: cmd.Name, Stdin: cmd.Stdin, Stdout: run.log.writer(name, i, false), Stderr: run.log.writer(name, i, true)}
		ignoring := unsupportedResources(s.config)
		maps.Copy(ignoring, map[string]bool{
			"devices":      len(s.config.Devices) > 0,
			"network_mode": !slices.Contains([]string{"", "bridge", "host"}, s.config.NetworkMode),
			"scale":        s.config.GetScale() > 1,
		})
		if ignored := unsupported(ignoring); ignored != "" {
			fmt.Fprintf(cmd.Stderr, "Service %s: ignoring %s\n", name, ignored)
		}
		for _, dependency := range slices.Sorted(maps.Keys(s.config.DependsOn)) {
			if s.config.DependsOn[dependency].Condition == types.ServiceConditionHealthy {
				fmt.Fprintf(cmd.Stderr, "Service %s: health checks are not run, it starts as soon as %s has started\n", name, dependency)
			}
		}
		run.services[name] = s
	}
	defer run.disconnect()
	warnings, err := run.connect(ctx)
	for _, warning := range warnings {
		fmt.Fprintln(cmd.Stderr, warning)
	}
	if err != nil {
		return err
	}
	return run.wait(ctx)
}

// ensureImage makes sure that the image of a service is in the store, by
// building or pulling it as the service and the options say.
func (cmd Command) ensureImage(ctx context.Context, state string, project *types.Project, s types.ServiceConfig, o composeRunOptions) (v1.Image, error) {
	image, platform, err := serviceImage(project, s)
	if err != nil {
		return nil, err
	}
	policy, every, err := s.GetPullPolicy()
	if err != nil {
		return nil, err
	}
	switch {
	case o.pull != "":
		policy = o.pull
	case policy == types.PullPolicyRefresh && every == 0:
		policy = "always"
	case policy != types.PullPolicyAlways && policy != types.PullPolicyNever && policy != types.PullPolicyBuild:
		// A refresh after some time would need the time of the last pull.
		policy = "missing"
	}
	pulls := cmd
	if o.quietPull {
		pulls.Stderr = io.Discard
	}
	local := func(pull string) (v1.Image, error) {
		return pulls.resolveRunImage(ctx, state, runOptions{image: image, pull: pull, platform: platform, eitherPlatform: eitherPlatform(s)})
	}
	if s.Build == nil {
		if policy == types.PullPolicyBuild {
			policy = "missing"
		}
		return local(policy)
	}
	// A service that can be built is built unless its image is here.
	if !o.build && policy != types.PullPolicyBuild {
		img, err := local("never")
		if err == nil || (!errors.Is(err, errNoImage) && !errors.Is(err, errPlatform) && !errors.Is(err, os.ErrNotExist)) {
			return img, err
		}
		if o.noBuild && s.Image != "" && policy != "never" {
			return local("missing")
		}
	}
	if o.noBuild {
		return nil, fmt.Errorf("%w %s, and --no-build was given", errNoImage, familiarImage(image))
	}
	if err := cmd.buildService(ctx, project, s, composeBuildOptions{}); err != nil {
		return nil, err
	}
	return local("never")
}

// serviceOptions translates a service into the options of a run. It also
// returns what it could not make of the service's configs and secrets.
func serviceOptions(project *types.Project, s types.ServiceConfig, image string, platform v1.Platform) (runOptions, []string, error) {
	o := runOptions{
		image: image, pull: "never", platform: platform, tty: s.Tty,
		workdir: s.WorkingDir, user: s.User, command: s.Command,
		hostname: cmp.Or(s.Hostname, s.Name), stopSignal: s.StopSignal,
		init: s.Init != nil && *s.Init, readOnly: s.ReadOnly,
		privileged: s.Privileged, capAdd: s.CapAdd, capDrop: s.CapDrop,
	}
	if _, err := guestCapabilities(o.privileged, o.capAdd, o.capDrop); err != nil {
		return o, nil, err
	}
	for name := range s.Networks {
		if project.Networks[name].Internal {
			if len(s.Networks) > 1 {
				return o, nil, errors.New("a service on an internal network can only join that one network")
			}
			o.internalNetwork = name
			o.policy = roomette.NetworkIsolated
		}
	}
	if s.Entrypoint != nil {
		o.entrypoint = s.Entrypoint
	}
	if o.workdir != "" && !path.IsAbs(o.workdir) {
		return o, nil, errors.New("working_dir requires an absolute Linux path")
	}
	var err error
	if o.size, err = serviceSize(s); err != nil {
		return o, nil, err
	}
	for _, name := range slices.Sorted(maps.Keys(s.Environment)) {
		// A variable without a value that the environment does not have is unset.
		if value := s.Environment[name]; value != nil {
			o.env = append(o.env, name+"="+*value)
		}
	}
	for _, p := range s.Ports {
		protocol := cmp.Or(p.Protocol, "tcp")
		published, err := strconv.ParseUint(cmp.Or(p.Published, "0"), 10, 16)
		if err != nil || p.Target == 0 || p.Target > 65535 || (protocol != "tcp" && protocol != "udp") {
			return o, nil, fmt.Errorf("unsupported port %s:%d/%s, publish one host port for one container port", p.Published, p.Target, protocol)
		}
		address := net.JoinHostPort(cmp.Or(p.HostIP, "0.0.0.0"), strconv.FormatUint(published, 10))
		o.ports = append(o.ports, publishedPort{protocol, address, uint16(p.Target)})
	}
	targets := map[string]bool{}
	for _, mount := range s.Volumes {
		v := volume{source: mount.Source, target: path.Clean(mount.Target), readonly: mount.ReadOnly}
		var t *tmpfsMount
		switch {
		case mount.Type == types.VolumeTypeTmpfs:
			t = &tmpfsMount{target: v.target}
			if mount.Tmpfs != nil && mount.Tmpfs.Size > 0 {
				t.options = append(t.options, fmt.Sprintf("size=%d", mount.Tmpfs.Size))
			}
			if mount.Tmpfs != nil && mount.Tmpfs.Mode != 0 {
				t.options = append(t.options, fmt.Sprintf("mode=%o", mount.Tmpfs.Mode))
			}
			if mount.ReadOnly {
				t.options = append(t.options, "ro")
			}
		case mount.Type == types.VolumeTypeVolume && mount.Source == "":
			// The file system of a container does not outlive it either, but
			// a read-only one needs the volume to write to.
			if !s.ReadOnly {
				continue
			}
			copied := writableCopy(v.target)
			t = &copied
		case mount.Type == types.VolumeTypeVolume:
			v.named, v.source = true, cmp.Or(project.Volumes[mount.Source].Name, mount.Source)
			v.nocopy = mount.Volume != nil && mount.Volume.NoCopy
			if !volumeName.MatchString(v.source) || !filepath.IsLocal(v.source) {
				return o, nil, fmt.Errorf("unsupported volume name %q", v.source)
			}
		case mount.Type != types.VolumeTypeBind:
			return o, nil, fmt.Errorf("unsupported %s mount at %s", mount.Type, mount.Target)
		}
		if !path.IsAbs(mount.Target) || v.target == "/" || targets[v.target] {
			return o, nil, fmt.Errorf("invalid or repeated mount target %q", mount.Target)
		}
		targets[v.target] = true
		if t != nil {
			o.tmpfs = append(o.tmpfs, *t)
		} else {
			o.volumes = append(o.volumes, v)
		}
	}
	for _, spec := range s.Tmpfs {
		t, err := parseTmpfs("tmpfs", spec)
		if err != nil {
			return o, nil, err
		}
		if targets[t.target] {
			return o, nil, fmt.Errorf("invalid or repeated mount target %q", t.target)
		}
		targets[t.target] = true
		o.tmpfs = append(o.tmpfs, t)
	}
	warnings, err := serviceFiles(project, s, &o, targets)
	return o, warnings, err
}

// serviceSize returns the CPUs and the memory of a service's guest: its
// limits, which the Compose file sets with cpus and mem_limit or under
// deploy.resources.limits. The loader has made sure that the two agree
// where both are set.
func serviceSize(s types.ServiceConfig) (guestSize, error) {
	cpus, cpusName := float64(s.CPUS), "cpus"
	memory, memoryName := int64(s.MemLimit), "mem_limit"
	if s.Deploy != nil && s.Deploy.Resources.Limits != nil {
		limits := s.Deploy.Resources.Limits
		if cpus == 0 {
			cpus, cpusName = float64(limits.NanoCPUs), "deploy.resources.limits.cpus"
		}
		if memory == 0 {
			memory, memoryName = int64(limits.MemoryBytes), "deploy.resources.limits.memory"
		}
	}
	var size guestSize
	var err error
	if size.cpus, err = guestCPUs(cpusName, strconv.FormatFloat(cpus, 'g', -1, 32), cpus); err != nil {
		return size, err
	}
	size.memory, err = guestMemory(memoryName, units.BytesSize(float64(memory)), memory)
	return size, err
}

// unsupportedResources names the settings of a service's resources that a
// guest does not have: it has its CPUs and its memory, and nothing to share
// them out or to limit more.
func unsupportedResources(s types.ServiceConfig) map[string]bool {
	ignored := map[string]bool{
		"cpu_count": s.CPUCount != 0, "cpu_percent": s.CPUPercent != 0, "cpu_period": s.CPUPeriod != 0, "cpu_quota": s.CPUQuota != 0,
		"cpu_rt_period": s.CPURTPeriod != 0, "cpu_rt_runtime": s.CPURTRuntime != 0, "cpu_shares": s.CPUShares != 0, "cpuset": s.CPUSet != "",
		"mem_reservation": s.MemReservation != 0, "memswap_limit": s.MemSwapLimit != 0, "mem_swappiness": s.MemSwappiness != 0,
		"oom_kill_disable": s.OomKillDisable, "oom_score_adj": s.OomScoreAdj != 0, "pids_limit": s.PidsLimit != 0,
	}
	if s.Deploy != nil {
		ignored["deploy.resources.limits.pids"] = s.Deploy.Resources.Limits != nil && s.Deploy.Resources.Limits.Pids != 0
		ignored["deploy.resources.reservations"] = s.Deploy.Resources.Reservations != nil
	}
	return ignored
}

// serviceFiles adds the configs and secrets of a service to its options: a
// config is a file at the root and a secret one in /run/secrets, unless the
// service says where. What the Compose file or a variable of the environment
// holds becomes a file of the container, readable by all and owned by its
// user unless the service says otherwise. A file of the host is mounted as it
// is, like a volume, which is also what Docker Compose does. It returns what
// the service asks for in vain.
func serviceFiles(project *types.Project, s types.ServiceConfig, o *runOptions, targets map[string]bool) (warnings []string, err error) {
	type entry struct {
		kind, dir string
		ref       types.FileReferenceConfig
		from      types.FileObjectConfig
	}
	var entries []entry
	for _, c := range s.Configs {
		entries = append(entries, entry{"config", "/", types.FileReferenceConfig(c), types.FileObjectConfig(project.Configs[c.Source])})
	}
	for _, c := range s.Secrets {
		entries = append(entries, entry{"secret", "/run/secrets/", types.FileReferenceConfig(c), types.FileObjectConfig(project.Secrets[c.Source])})
	}
	for _, e := range entries {
		ref, from := e.ref, e.from
		fail := func(format string, args ...any) ([]string, error) {
			return nil, fmt.Errorf(e.kind+" "+ref.Source+": "+format, args...)
		}
		target := cmp.Or(ref.Target, ref.Source)
		if !path.IsAbs(target) {
			target = e.dir + target
		}
		if target = path.Clean(target); target == "/" || targets[target] {
			return fail("invalid or repeated mount target %q", target)
		}
		targets[target] = true
		content, given := from.Content, from.Content != ""
		if from.Environment != "" {
			if content, given = project.Environment[from.Environment]; !given {
				return fail("the variable %s is not set", from.Environment)
			}
		}
		switch {
		case bool(from.External) || from.Driver != "" || from.TemplateDriver != "":
			return fail("it is external or has a driver, which is not supported")
		case given:
			f := containerFile{target: target, content: content, mode: 0444, uid: -1, gid: -1}
			if ref.Mode != nil {
				f.mode = uint32(*ref.Mode) & 0777
			}
			for _, id := range []struct {
				text string
				to   *int64
			}{{ref.UID, &f.uid}, {ref.GID, &f.gid}} {
				if id.text == "" {
					continue
				}
				n, err := strconv.ParseUint(id.text, 10, 32)
				if err != nil {
					return fail("the owner %q is not a number", id.text)
				}
				*id.to = int64(n)
			}
			o.files = append(o.files, f)
		case from.File == "":
			return fail("it has no file, variable or content")
		default:
			if _, err := os.Stat(from.File); err != nil {
				return fail("%w", err)
			}
			if ref.UID != "" || ref.GID != "" || ref.Mode != nil {
				warnings = append(warnings, fmt.Sprintf("%s %s is mounted from its file, which keeps its owner and mode", e.kind, ref.Source))
			}
			o.volumes = append(o.volumes, volume{source: from.File, target: target, readonly: true})
		}
	}
	return warnings, nil
}

func freeAddress(protocol, ip string) (string, error) {
	if protocol == "udp" {
		conn, err := net.ListenPacket("udp", net.JoinHostPort(ip, "0"))
		if err != nil {
			return "", err
		}
		defer conn.Close()
		return conn.LocalAddr().String(), nil
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		return "", err
	}
	defer ln.Close()
	return ln.Addr().String(), nil
}

type service struct {
	config  types.ServiceConfig
	options runOptions
	out     Command // Prints with the name of the service.

	started chan struct{} // Closed when its process exists, or has run.
	once    sync.Once
	done    chan struct{} // Closed when it will not run again. Then code and err are set.
	code    int
	err     error // Why it did not run.
}

func (s *service) markStarted() { s.once.Do(func() { close(s.started) }) }

// serviceRun is the state of one compose run.
//
// Each service has its own guest. Services on the same network reach
// one another by name over TCP and UDP. Published ports are available
// on the host, including to services with network_mode set to host.
type serviceRun struct {
	options  composeRunOptions
	services map[string]*service
	log      *serviceLog
	// start runs the container of a service until it exits.
	start func(context.Context, *service, runOptions) error
	// Each internal network has its own guests and DNS. The empty key
	// is the ordinary project network.
	networks map[string]*roomette.Network
}

// hostNetwork is whether a service has the host's network instead of a
// place in its project's.
func hostNetwork(s types.ServiceConfig) bool { return s.NetworkMode == "host" }

// connect puts the services on the project's network, each with its names
// and its published ports, and gives every service the hosts file that
// finds the others. A service keeps its place, and so its address, when it
// restarts. It returns what it could not make of the extra hosts, and an
// error where a port could not be published.
func (r *serviceRun) connect(ctx context.Context) (warnings []string, err error) {
	names := slices.Sorted(maps.Keys(r.services))
	r.networks = make(map[string]*roomette.Network)
	for _, name := range names {
		s := r.services[name]
		if hostNetwork(s.config) {
			s.options.loopback = true
			continue
		}
		key := s.options.internalNetwork
		lan := r.networks[key]
		if lan == nil {
			// It outlasts ctx for the grace period of the services.
			lan, err = roomette.NewNetworkWithPolicy(context.WithoutCancel(ctx), s.options.policy)
			if err != nil {
				return warnings, err
			}
			r.networks[key] = lan
		}
		if s.options.network, err = lan.Join(serviceNames(s.config)...); err != nil {
			return warnings, fmt.Errorf("service %s: %w", name, err)
		}
		for _, port := range s.options.ports {
			if err = s.options.network.Publish(port.protocol, port.address, port.guest); err != nil {
				return warnings, fmt.Errorf("service %s: %w", name, err)
			}
		}
	}
	for _, name := range names {
		s := r.services[name]
		// As in Docker, a container finds its own names too. The names of
		// the others are the network's to resolve as well; the hosts file
		// adds what a link calls them, and serves a program that asks no
		// name server.
		own := roomette.GuestIP
		if s.options.network != nil {
			own = s.options.network.IP()
		}
		s.options.hosts = []string{own + " " + strings.Join(serviceNames(s.config), " ")}
		s.options.direct = nil
		for _, other := range names {
			peer := r.services[other].options
			if other == name || s.options.network == nil || peer.network == nil || peer.internalNetwork != s.options.internalNetwork {
				continue
			}
			called := serviceNames(r.services[other].config)
			for _, link := range s.config.Links {
				if linked, alias, ok := strings.Cut(link, ":"); ok && linked == other {
					called = append(called, alias)
				}
			}
			s.options.hosts = append(s.options.hosts, peer.network.IP()+" "+strings.Join(called, " "))
			s.options.direct = append(s.options.direct, called...)
		}
		for _, host := range slices.Sorted(maps.Keys(s.config.ExtraHosts)) {
			for _, ip := range s.config.ExtraHosts[host] {
				if ip == "host-gateway" {
					// As in Docker, the host itself.
					ip = roomette.HostIP
				}
				if net.ParseIP(ip) == nil {
					warnings = append(warnings, fmt.Sprintf("Service %s: ignoring the extra host %s, %q is not an IP address", name, host, ip))
					continue
				}
				s.options.hosts = append(s.options.hosts, ip+" "+host)
			}
		}
	}
	return warnings, nil
}

// disconnect closes all of the project's networks and published ports.
func (r *serviceRun) disconnect() {
	for _, lan := range r.networks {
		lan.Close()
	}
}

// serviceNames returns what other services call s.
func serviceNames(s types.ServiceConfig) []string {
	names := []string{s.Name}
	add := func(name string) {
		if name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	add(s.ContainerName)
	add(s.Hostname)
	for _, network := range slices.Sorted(maps.Keys(s.Networks)) {
		if s.Networks[network] != nil {
			for _, alias := range s.Networks[network].Aliases {
				add(alias)
			}
		}
	}
	return names
}

// wait starts the services and returns when the last has exited.
func (r *serviceRun) wait(ctx context.Context) error {
	group, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	// An interruption is told as it comes, in a goroutine of its own, and
	// before wait returns: the services may all have stopped first.
	said := make(chan struct{})
	say := context.AfterFunc(ctx, func() {
		r.log.event("", "Stopping the services")
		close(said)
	})
	defer func() {
		if !say() {
			<-said
		}
	}()
	names := slices.Sorted(maps.Keys(r.services))
	finished := make(chan string, len(names))
	for _, name := range names {
		s := r.services[name]
		go func() {
			// A service that waits for this one sees it finished only after
			// the loop below was told, and so comes after it there.
			defer func() { finished <- name; close(s.done) }()
			if s.err = r.dependencies(group, s); s.err == nil {
				r.supervise(group, s)
			}
		}()
	}
	var failure error
	var first *service
	for range names {
		name := <-finished
		s := r.services[name]
		if group.Err() != nil {
			continue
		}
		switch {
		case s.err != nil:
			failure = fmt.Errorf("service %s: %w", name, s.err)
			stop(failure)
		case r.options.abort || name == r.options.exitCodeFrom:
			// A service that only prepares for the one whose status counts,
			// such as a migration, may exit before it.
			first = s
			r.log.event("", "Stopping the other services")
			stop(errors.New("a service exited"))
		}
	}
	for _, name := range names {
		r.services[name].out.Stdout.(*lineWriter).flush()
		r.services[name].out.Stderr.(*lineWriter).flush()
	}
	switch {
	case ctx.Err() != nil:
		return context.Cause(ctx)
	case failure != nil:
		return failure
	case r.options.exitCodeFrom != "":
		// All services may have exited without one stopping the others.
		first = r.services[r.options.exitCodeFrom]
	}
	if first != nil && first.code != 0 {
		return ExitStatus(first.code)
	}
	return nil
}

// dependencies waits until s may start.
func (r *serviceRun) dependencies(ctx context.Context, s *service) error {
	for _, name := range slices.Sorted(maps.Keys(s.config.DependsOn)) {
		dependency, on := r.services[name], s.config.DependsOn[name]
		if dependency == nil {
			continue // It is not part of this run.
		}
		var err error
		if on.Condition == types.ServiceConditionCompletedSuccessfully {
			select {
			case <-dependency.done:
			case <-ctx.Done():
				return context.Cause(ctx)
			}
			if dependency.err != nil {
				err = fmt.Errorf("%s, which it depends on, did not run", name)
			} else if dependency.code != 0 {
				err = fmt.Errorf("%s, which it depends on, exited with status %d", name, dependency.code)
			}
		} else {
			select {
			case <-dependency.started:
			case <-dependency.done:
				select {
				case <-dependency.started:
				default:
					err = fmt.Errorf("%s, which it depends on, did not start", name)
				}
			case <-ctx.Done():
				return context.Cause(ctx)
			}
		}
		if err != nil && on.Required {
			return err
		}
	}
	return nil
}

// supervise runs s, and again as its restart policy says, until it stays
// stopped or the context ends.
func (r *serviceRun) supervise(ctx context.Context, s *service) {
	name := s.config.Name
	delay := 100 * time.Millisecond
	for restarts := 0; ; restarts++ {
		o := s.options
		o.started = s.markStarted
		began := time.Now()
		err := r.start(ctx, s, o)
		var status ExitStatus
		switch {
		case err == nil:
			s.code = 0
		case errors.As(err, &status):
			s.code = status.ExitCode()
		default:
			// A service that was stopped before it had started did not fail.
			if ctx.Err() == nil {
				s.err = err
			}
			return
		}
		// It ran, if too briefly for the guest to say so.
		s.markStarted()
		r.log.event(name, fmt.Sprintf("exited with code %d", s.code))
		if ctx.Err() != nil || !restartService(s.config.Restart, s.code, restarts) {
			return
		}
		// Like Docker, wait twice as long each time, and start over once the
		// service has stayed up for a while.
		if time.Since(began) > 10*time.Second {
			delay = 100 * time.Millisecond
		}
		r.log.event(name, fmt.Sprintf("restarting in %s", delay))
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(2*delay, time.Minute)
	}
}

// restartService applies a restart policy: no, always, unless-stopped or
// on-failure with an optional number of retries.
func restartService(policy string, code, restarts int) bool {
	kind, limit, limited := strings.Cut(policy, ":")
	switch kind {
	case types.RestartPolicyAlways, types.RestartPolicyUnlessStopped:
		return true
	case types.RestartPolicyOnFailure:
		retries, err := strconv.Atoi(limit)
		return code != 0 && (!limited || err != nil || restarts < retries)
	}
	return false
}

// serviceLog prints the output of all services line by line, each line with
// the name of its service.
type serviceLog struct {
	mu             sync.Mutex
	stdout, stderr io.Writer
	width          int
	prefix, color  bool
}

// The colors that Docker Compose gives to its services, in its order.
var serviceColors = []string{"36", "33", "32", "35", "34", "96", "93", "92", "95", "94"}

func (l *serviceLog) paint(index int, text string) string {
	if !l.color {
		return text
	}
	return "\x1b[" + serviceColors[index%len(serviceColors)] + "m" + text + "\x1b[0m"
}

func (l *serviceLog) writer(name string, index int, errors bool) *lineWriter {
	w := &lineWriter{log: l, out: l.stdout}
	if errors {
		w.out = l.stderr
	}
	if l.prefix {
		w.prefix = l.paint(index, fmt.Sprintf("%-*s |", l.width, name)) + " "
	}
	return w
}

// event reports what happened to a service, or to all with an empty name.
func (l *serviceLog) event(name, text string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintln(l.stderr, strings.TrimSpace(name+" "+text))
}

// lineWriter passes on whole lines, so that the lines of services that write
// at the same time do not mix.
type lineWriter struct {
	log    *serviceLog
	out    io.Writer
	prefix string
	buf    []byte
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.log.mu.Lock()
	defer w.log.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		end := bytes.IndexByte(w.buf, '\n') + 1
		if end == 0 && len(w.buf) < 64<<10 {
			return len(p), nil
		}
		if end == 0 {
			// Break a line that is too long to hold.
			w.buf, end = append(w.buf, '\n'), len(w.buf)+1
		}
		if _, err := w.out.Write(append([]byte(w.prefix), w.buf[:end]...)); err != nil {
			return 0, err
		}
		w.buf = append(w.buf[:0], w.buf[end:]...)
	}
}

// flush prints what a service wrote last without ending the line.
func (w *lineWriter) flush() {
	w.log.mu.Lock()
	defer w.log.mu.Unlock()
	if len(w.buf) > 0 {
		w.out.Write(append(append([]byte(w.prefix), w.buf...), '\n'))
		w.buf = nil
	}
}
