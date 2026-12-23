package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/adrianliechti/roomette"
	"github.com/docker/go-units"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/network"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

// A guestRunner runs a container in a guest of its own until the
// container's process has exited, and returns nil or an ExitStatus for a
// process that ran. It calls started once the process exists.
type guestRunner func(ctx context.Context, o runOptions, stdout, stderr io.Writer, started func(runningGuest)) error

// A runningGuest is the guest of a container while its process runs.
type runningGuest interface {
	// signal sends a signal, by its name, to the container's process.
	signal(name string) bool
	// exec runs another process beside it.
	exec(ctx context.Context, p guestProcess) (int, error)
	// process is how the container's process runs, which another one
	// starts from.
	process() specs.Process
	// user is who a user of the image is.
	user(name string) (specs.User, error)
}

// liveGuest is a runningGuest of Roomette's.
type liveGuest struct {
	services *guestServices
	spec     *specs.Spec
	accounts imageAccounts
}

func (g *liveGuest) signal(name string) bool { return g.services.requestStop(name) }
func (g *liveGuest) exec(ctx context.Context, p guestProcess) (int, error) {
	return g.services.exec(ctx, p)
}
func (g *liveGuest) process() specs.Process               { return *g.spec.Process }
func (g *liveGuest) user(name string) (specs.User, error) { return g.accounts.user(name) }

// runGuest is the daemon's guestRunner: a guest of Roomette's.
func (d *daemon) runGuest(ctx context.Context, o runOptions, stdout, stderr io.Writer, started func(runningGuest)) error {
	var guest liveGuest
	o.daemon = d
	o.attach = func(services *guestServices, spec *specs.Spec, accounts imageAccounts) {
		guest = liveGuest{services, spec, accounts}
	}
	o.started = func() { started(&guest) }
	return Command{Name: d.cmd.Name, Stdout: stdout, Stderr: stderr}.runContainer(ctx, o)
}

// containerRecord is what the daemon keeps of a container, in container.json
// of its directory, from one daemon to the next.
type containerRecord struct {
	ID           string
	Name         string // Without Docker's leading slash.
	Created      time.Time
	Image        string // As the client named it.
	ImageID      string // The digest of the image in the store.
	Platform     v1.Platform
	Config       *container.Config // With what the image adds.
	HostConfig   *container.HostConfig
	Networks     map[string]*network.EndpointSettings // By name, each with its NetworkID.
	State        containerState
	RestartCount int
}

type containerState struct {
	Status     container.ContainerState
	ExitCode   int
	Error      string `json:",omitempty"`
	StartedAt  time.Time
	FinishedAt time.Time
	// Stopped is a stop of a client's, which a restart policy respects.
	Stopped bool `json:",omitempty"`
}

// A daemonContainer is a container of the daemon, which runs in a guest of
// its own while it runs. A container that runs again has a new guest, with
// the same disk and so the same files.
type daemonContainer struct {
	d      *daemon
	dir    string
	output *containerOutput

	mu         sync.Mutex
	rec        containerRecord
	run        *containerRun // The run that starts or runs.
	files      chan struct{} // While a guest has its files and it does not run: closed after.
	supervised bool          // Its runs are supervised: it runs, or restarts.
	wake       chan struct{} // Closed to end the wait for a restart.
	exits      int           // The runs that have ended.
	changed    chan struct{} // Closed and replaced when its state changes.
	removed    chan struct{} // Closed once it is removed.
	gone       bool
	health     *container.Health
	execIDs    []string
}

// A containerRun is one run of a container: its guest, from its start to the
// exit of its process.
type containerRun struct {
	ctx     context.Context
	cancel  context.CancelFunc // Ends the guest at once.
	started chan struct{}      // Closed once the process exists, or the run has ended.
	done    chan struct{}      // Closed once the run has ended and its output is logged.
	guest   runningGuest       // Set once the process exists.
	err     error              // Why the run failed, when it failed before the process ran.
	stopped bool               // A stop was asked for: it does not restart.
	stdin   *io.PipeWriter     // Its standard input, when it is open.
	once    sync.Once          // Closes stdin.
	resize  chan specs.Box
	network *daemonNetwork
	member  *networkMember
	ports   network.PortMap
}

func (r *containerRun) closeStdin() {
	if r.stdin != nil {
		r.once.Do(func() { r.stdin.Close() })
	}
}

func (c *daemonContainer) id() string { return c.rec.ID }

// logSize is the size at which a container's log is replaced, where its
// log options do not say: it keeps two of them.
const logSize = 16 << 20

func (d *daemon) loadContainers() error {
	dir := filepath.Join(d.state, "containers")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(dir, entry.Name(), "container.json"))
		if err != nil {
			continue
		}
		var rec containerRecord
		if err := json.Unmarshal(data, &rec); err != nil || rec.ID != entry.Name() || rec.Config == nil || rec.HostConfig == nil {
			continue
		}
		c, err := d.newContainer(rec)
		if err != nil {
			return err
		}
		switch rec.State.Status {
		case container.StateRemoving:
			c.mu.Lock()
			c.gone = true
			c.mu.Unlock()
			c.output.close()
			os.RemoveAll(c.dir)
			continue
		case container.StateRunning, container.StateRestarting, container.StatePaused:
			// The daemon ended without stopping it.
			c.rec.State.Status, c.rec.State.ExitCode, c.rec.State.FinishedAt = container.StateExited, 255, time.Now()
			c.saveLocked()
		}
		d.containers[rec.ID] = c
	}
	return nil
}

func (d *daemon) newContainer(rec containerRecord) (*daemonContainer, error) {
	dir := filepath.Join(d.state, "containers", rec.ID)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	size := int64(logSize)
	if s := rec.HostConfig.LogConfig.Config["max-size"]; s != "" {
		if n, err := units.FromHumanSize(s); err == nil && n > 0 {
			size = n
		}
	}
	output, err := openOutput(filepath.Join(dir, "log"), size)
	if err != nil {
		return nil, err
	}
	return &daemonContainer{d: d, dir: dir, output: output, rec: rec, changed: make(chan struct{}), removed: make(chan struct{})}, nil
}

// restartContainers starts the containers that their restart policy has
// run whenever the daemon does.
func (d *daemon) restartContainers() {
	d.mu.Lock()
	var start []*daemonContainer
	for _, c := range d.containers {
		switch c.rec.HostConfig.RestartPolicy.Name {
		case container.RestartPolicyAlways:
			start = append(start, c)
		case container.RestartPolicyUnlessStopped:
			if !c.rec.State.Stopped {
				start = append(start, c)
			}
		}
	}
	d.mu.Unlock()
	for _, c := range start {
		go func() {
			if err := c.start(d.ctx); err != nil && !errors.Is(err, errNotModified) {
				d.logf("container %s did not start: %v", c.rec.Name, err)
			}
		}()
	}
}

// saveLocked writes the record of a container, which the caller has
// locked.
func (c *daemonContainer) saveLocked() error {
	if c.gone {
		return nil
	}
	return writeAtomic(filepath.Join(c.dir, "container.json"), func(w io.Writer) error { return json.NewEncoder(w).Encode(c.rec) })
}

// changedLocked wakes those that wait for a change of the container's state.
func (c *daemonContainer) changedLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// attributes are those of the container's events: its name, its image and
// its labels.
func (c *daemonContainer) attributesLocked(extra ...string) map[string]string {
	a := maps.Clone(c.rec.Config.Labels)
	if a == nil {
		a = map[string]string{}
	}
	a["name"], a["image"] = c.rec.Name, c.rec.Image
	for i := 0; i+1 < len(extra); i += 2 {
		a[extra[i]] = extra[i+1]
	}
	return a
}

func (c *daemonContainer) eventLocked(action events.Action, extra ...string) {
	c.d.events.publish(events.ContainerEventType, action, c.rec.ID, c.attributesLocked(extra...))
}

// findContainer finds a container by its ID, its name, or the start of its
// ID.
func (d *daemon) findContainer(ref string) (*daemonContainer, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if c, ok := d.containers[ref]; ok {
		return c, nil
	}
	name := strings.TrimPrefix(ref, "/")
	for _, c := range d.containers {
		if c.rec.Name == name {
			return c, nil
		}
	}
	var found *daemonContainer
	for id, c := range d.containers {
		if ref != "" && strings.HasPrefix(id, ref) {
			if found != nil {
				return nil, notFound("multiple IDs found with provided prefix: %s", ref)
			}
			found = c
		}
	}
	if found == nil {
		return nil, notFound("No such container: %s", ref)
	}
	return found, nil
}

// start runs the container in a new guest, and returns once its process
// exists, or the run has ended before.
func (c *daemonContainer) start(ctx context.Context) error {
	d := c.d
	d.mu.Lock()
	stopping := d.stopping
	d.mu.Unlock()
	if stopping {
		return apiError{503, errors.New("the daemon is stopping")}
	}
	c.mu.Lock()
	if c.gone {
		c.mu.Unlock()
		return notFound("No such container: %s", c.rec.ID)
	}
	if c.supervised {
		c.mu.Unlock()
		return errNotModified
	}
	c.rec.State.Stopped = false
	run, o, err := c.prepareLocked()
	if err != nil {
		c.rec.State.Error = err.Error()
		c.saveLocked()
		c.mu.Unlock()
		return err
	}
	c.supervised = true
	c.mu.Unlock()
	d.supervised.Add(1)
	go c.supervise(run, o)
	select {
	case <-run.started:
	case <-ctx.Done():
		return ctx.Err()
	}
	if run.err != nil && run.guest == nil {
		return run.err
	}
	return nil
}

// prepareLocked makes the next run of the container: its options, its part
// in its network and its published ports.
func (c *daemonContainer) prepareLocked() (*containerRun, runOptions, error) {
	rec := c.rec
	cfg, host := rec.Config, rec.HostConfig
	o := runOptions{
		image: rec.ImageID, pull: "never", platform: rec.Platform, tty: cfg.Tty,
		user: cfg.User, workdir: cfg.WorkingDir, command: cfg.Cmd, entrypoint: cfg.Entrypoint,
		readOnly: host.ReadonlyRootfs, init: host.Init != nil && *host.Init,
		privileged: host.Privileged, capAdd: host.CapAdd, capDrop: host.CapDrop,
		hostname: cfg.Hostname, stopSignal: cfg.StopSignal, dir: c.dir,
	}
	if o.entrypoint == nil {
		o.entrypoint = []string{}
	}
	if o.workdir != "" && !path.IsAbs(o.workdir) {
		return nil, o, badRequest("the working directory %q is not an absolute path", o.workdir)
	}
	// As in Docker, the container finds its host name in its environment.
	o.env = append([]string{"HOSTNAME=" + cfg.Hostname}, cfg.Env...)
	var err error
	if o.size, err = hostConfigSize(host); err != nil {
		return nil, o, badRequest("%v", err)
	}
	if o.volumes, o.tmpfs, err = c.d.containerMounts(host); err != nil {
		return nil, o, err
	}
	if host.ConsoleSize[0] > 0 && host.ConsoleSize[1] > 0 {
		o.console = specs.Box{Height: host.ConsoleSize[0], Width: host.ConsoleSize[1]}
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(c.d.ctx))
	run := &containerRun{ctx: ctx, cancel: cancel, started: make(chan struct{}), done: make(chan struct{}), resize: make(chan specs.Box, 1)}
	if cfg.OpenStdin {
		var r *io.PipeReader
		r, run.stdin = io.Pipe()
		o.input = r
	}
	if cfg.Tty {
		o.resize = run.resize
	}
	if err := c.connectLocked(run, &o); err != nil {
		cancel()
		return nil, o, err
	}
	return run, o, nil
}

// hostConfigSize is the guest's CPUs and memory for the container's limits:
// zero for the defaults of a container.
func hostConfigSize(host *container.HostConfig) (guestSize, error) {
	var size guestSize
	var err error
	cpus := float64(host.NanoCPUs) / 1e9
	if cpus == 0 && host.CPUQuota > 0 && host.CPUPeriod > 0 {
		cpus = float64(host.CPUQuota) / float64(host.CPUPeriod)
	}
	if size.cpus, err = guestCPUs("--cpus", strconv.FormatFloat(cpus, 'g', -1, 64), cpus); err != nil {
		return size, err
	}
	size.memory, err = guestMemory("--memory", units.BytesSize(float64(host.Memory)), host.Memory)
	return size, err
}

// containerMounts translates the binds and mounts of a container into the
// volumes and file systems in memory of a run.
func (d *daemon) containerMounts(host *container.HostConfig) ([]volume, []tmpfsMount, error) {
	var vs []volume
	var ts []tmpfsMount
	targets := map[string]bool{}
	add := func(target string) error {
		if targets[target] {
			return badRequest("duplicate mount point: %s", target)
		}
		targets[target] = true
		return nil
	}
	for _, bind := range host.Binds {
		v, err := parseBind(bind)
		if err != nil {
			return nil, nil, badRequest("%v", err)
		}
		if err := add(v.target); err != nil {
			return nil, nil, err
		}
		vs = append(vs, v)
	}
	for _, m := range host.Mounts {
		target, err := mountTarget("mount", m.Target)
		if err != nil {
			return nil, nil, badRequest("%v", err)
		}
		switch m.Type {
		case mount.TypeBind:
			if !d.isDockerSocket(m.Source) && (m.BindOptions == nil || !m.BindOptions.CreateMountpoint) {
				if _, err := os.Stat(m.Source); err != nil {
					return nil, nil, badRequest("invalid mount config for type \"bind\": bind source path does not exist: %s", m.Source)
				}
			}
			vs = append(vs, volume{source: m.Source, target: target, readonly: m.ReadOnly})
		case mount.TypeVolume:
			if m.Source == "" {
				// An anonymous volume is part of the container's files.
				continue
			}
			if !volumeName.MatchString(m.Source) {
				return nil, nil, badRequest("invalid volume name %q", m.Source)
			}
			v := volume{source: m.Source, target: target, readonly: m.ReadOnly, named: true}
			if m.VolumeOptions != nil {
				v.nocopy = m.VolumeOptions.NoCopy
				if m.VolumeOptions.Subpath != "" {
					return nil, nil, badRequest("timmy does not mount a subpath of a volume")
				}
			}
			vs = append(vs, v)
		case mount.TypeTmpfs:
			t := tmpfsMount{target: target}
			if o := m.TmpfsOptions; o != nil {
				if o.SizeBytes > 0 {
					t.options = append(t.options, fmt.Sprintf("size=%d", o.SizeBytes))
				}
				if o.Mode != 0 {
					t.options = append(t.options, fmt.Sprintf("mode=%o", o.Mode.Perm()|o.Mode&os.ModeSticky>>11))
				}
			}
			if m.ReadOnly {
				t.options = append(t.options, "ro")
			}
			ts = append(ts, t)
		default:
			return nil, nil, badRequest("timmy does not mount a %s", m.Type)
		}
		if err := add(target); err != nil {
			return nil, nil, err
		}
	}
	for _, target := range slices.Sorted(maps.Keys(host.Tmpfs)) {
		spec := target
		if options := host.Tmpfs[target]; options != "" {
			spec += ":" + options
		}
		t, err := parseTmpfs("tmpfs", spec)
		if err != nil {
			return nil, nil, badRequest("%v", err)
		}
		if err := add(t.target); err != nil {
			return nil, nil, err
		}
		ts = append(ts, t)
	}
	return vs, ts, nil
}

// parseBind reads a bind of the API: SOURCE:TARGET[:OPTIONS], where the
// source is a host path or the name of a volume.
func parseBind(s string) (volume, error) {
	spec := s
	var options []string
	if i := strings.LastIndexByte(spec, ':'); i > 0 && !strings.Contains(spec[i+1:], "/") {
		for _, option := range strings.Split(spec[i+1:], ",") {
			switch option {
			case "ro", "rw", "nocopy":
				options = append(options, option)
			case "z", "Z", "cached", "delegated", "consistent", "private", "rprivate", "shared", "rshared", "slave", "rslave":
				// A guest has no SELinux labels, and its shares no propagation.
			default:
				return volume{}, fmt.Errorf("invalid bind %q, unknown option %q", s, option)
			}
		}
		spec = spec[:i]
	}
	if len(options) > 0 {
		spec += ":" + strings.Join(options, ",")
	}
	return parseVolume(spec)
}

// connectLocked puts the container on its network, as its next run has it,
// and publishes its ports there.
func (c *daemonContainer) connectLocked(run *containerRun, o *runOptions) error {
	rec := c.rec
	cfg, host := rec.Config, rec.HostConfig
	mode := string(host.NetworkMode)
	own := roomette.GuestIP
	names := []string{cfg.Hostname}
	switch {
	case mode == "host":
		o.loopback = true
	case mode == "none":
		o.offline = true
	case strings.HasPrefix(mode, "container:"):
		return badRequest("timmy cannot share the network of another container: each container has a guest of its own")
	default:
		n, endpoint, err := c.primaryNetworkLocked()
		if err != nil {
			return err
		}
		names = []string{rec.Name, rec.ID[:12]}
		if endpoint != nil {
			names = append(names, endpoint.Aliases...)
		}
		if cfg.Hostname != "" && !slices.Contains(names, cfg.Hostname) {
			names = append(names, cfg.Hostname)
		}
		names = slices.DeleteFunc(names, func(name string) bool { return !hostName.MatchString(name) })
		member, err := n.join(c.d.ctx, rec.ID, rec.Name, names)
		if err != nil {
			return err
		}
		run.network, run.member = n, member
		o.network, o.policy = member.link, n.policy()
		own = member.link.IP()
		o.direct = n.names(rec.ID)
		ports, err := publishPorts(member.link, cfg, host)
		if err != nil {
			n.leave(rec.ID)
			return err
		}
		run.ports = ports
	}
	o.hosts = []string{own + " " + strings.Join(names, " ")}
	for _, extra := range host.ExtraHosts {
		line, err := parseAddHost(extra)
		if err != nil {
			if run.network != nil {
				run.network.leave(rec.ID)
			}
			return badRequest("%v", err)
		}
		o.hosts = append(o.hosts, line)
	}
	return nil
}

// primaryNetworkLocked is the network that a container's guest is on: the
// one of its network mode, or of the networks that it was given the first
// by priority and then by name. A guest has one network.
func (c *daemonContainer) primaryNetworkLocked() (*daemonNetwork, *network.EndpointSettings, error) {
	names := slices.Collect(maps.Keys(c.rec.Networks))
	// Docker's default network comes after those that a container was
	// given besides.
	slices.SortFunc(names, func(a, b string) int {
		return cmp.Or(cmp.Compare(c.rec.Networks[b].GwPriority, c.rec.Networks[a].GwPriority), cmpBool(a == "bridge", b == "bridge"), strings.Compare(a, b))
	})
	mode := string(c.rec.HostConfig.NetworkMode)
	if mode != "" && mode != "default" && mode != "bridge" {
		if _, ok := c.rec.Networks[mode]; ok {
			names = append([]string{mode}, slices.DeleteFunc(names, func(n string) bool { return n == mode })...)
		}
	}
	if len(names) == 0 {
		n, err := c.d.findNetwork(cmp.Or(mode, "bridge"))
		return n, nil, err
	}
	endpoint := c.rec.Networks[names[0]]
	n, err := c.d.findNetwork(cmp.Or(endpoint.NetworkID, names[0]))
	if err != nil {
		// A network of the same name that was made again.
		n, err = c.d.findNetwork(names[0])
	}
	if err != nil {
		return nil, nil, err
	}
	if len(names) > 1 {
		c.d.logf("container %s is on network %s only, not on %s: a guest has one network", c.rec.Name, names[0], strings.Join(names[1:], ", "))
	}
	return n, endpoint, nil
}

// cmpBool orders false before true.
func cmpBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

// publishPorts publishes the ports that a container binds, or with
// PublishAllPorts all that it exposes, at the host's ports. A binding
// without a host port gets a free one.
func publishPorts(link *roomette.Network, cfg *container.Config, host *container.HostConfig) (network.PortMap, error) {
	bindings := network.PortMap{}
	for port, list := range host.PortBindings {
		bindings[port] = slices.Clone(list)
	}
	if host.PublishAllPorts {
		for port := range cfg.ExposedPorts {
			if _, ok := bindings[port]; !ok {
				bindings[port] = []network.PortBinding{{}}
			}
		}
	}
	published := network.PortMap{}
	for _, port := range slices.SortedFunc(maps.Keys(bindings), func(a, b network.Port) int { return cmp.Compare(a.String(), b.String()) }) {
		proto := string(port.Proto())
		if proto != "tcp" && proto != "udp" {
			return nil, badRequest("timmy publishes TCP and UDP ports, not %s", port)
		}
		for _, b := range bindings[port] {
			hostPort, _, _ := strings.Cut(b.HostPort, "-")
			ip := ""
			if b.HostIP.IsValid() && !b.HostIP.IsUnspecified() {
				ip = b.HostIP.String()
			} else if b.HostIP.IsValid() && b.HostIP.Is4() {
				ip = "0.0.0.0"
			}
			address := net.JoinHostPort(ip, cmp.Or(hostPort, "0"))
			if hostPort == "" || hostPort == "0" {
				free, err := freeAddress(proto, ip)
				if err != nil {
					return nil, err
				}
				_, number, _ := net.SplitHostPort(free)
				address = net.JoinHostPort(ip, number)
			}
			if err := link.Publish(proto, address, port.Num()); err != nil {
				return nil, apiError{500, fmt.Errorf("Bind for %s failed: port is already allocated", address)}
			}
			_, number, _ := net.SplitHostPort(address)
			if ip == "" {
				published[port] = append(published[port],
					network.PortBinding{HostIP: netip.IPv4Unspecified(), HostPort: number},
					network.PortBinding{HostIP: netip.IPv6Unspecified(), HostPort: number})
			} else {
				published[port] = append(published[port], network.PortBinding{HostIP: netip.MustParseAddr(ip), HostPort: number})
			}
		}
	}
	return published, nil
}

// supervise runs the container, and again as its restart policy says, until
// it stays stopped. Then it may remove it.
func (c *daemonContainer) supervise(run *containerRun, o runOptions) {
	d := c.d
	defer d.supervised.Done()
	delay := 100 * time.Millisecond
	for {
		began := time.Now()
		code, failure := c.runOnce(run, o)
		c.mu.Lock()
		policy := c.rec.HostConfig.RestartPolicy
		d.mu.Lock()
		stopping := d.stopping
		d.mu.Unlock()
		restart := !run.stopped && !c.rec.State.Stopped && !c.gone && !stopping && failure == nil && restartPolicy(policy, code, c.rec.RestartCount)
		if !restart {
			c.supervised = false
			autoRemove := c.rec.HostConfig.AutoRemove && !c.gone
			c.changedLocked()
			c.mu.Unlock()
			if autoRemove {
				d.removeContainer(c, true)
			}
			return
		}
		if time.Since(began) > 10*time.Second {
			delay = 100 * time.Millisecond
		}
		c.rec.State.Status = container.StateRestarting
		c.rec.RestartCount++
		c.wake = make(chan struct{})
		wake := c.wake
		c.saveLocked()
		c.changedLocked()
		c.mu.Unlock()
		select {
		case <-time.After(delay):
		case <-wake:
		case <-d.ctx.Done():
		}
		delay = min(2*delay, time.Minute)
		c.mu.Lock()
		var err error
		if c.gone || c.rec.State.Stopped || d.ctx.Err() != nil {
			err = errors.New("stopped")
		} else {
			run, o, err = c.prepareLocked()
		}
		if err != nil {
			if c.rec.State.Status == container.StateRestarting {
				c.rec.State.Status = container.StateExited
				c.saveLocked()
			}
			c.supervised = false
			c.changedLocked()
			c.mu.Unlock()
			return
		}
		c.eventLocked(events.ActionRestart)
		c.mu.Unlock()
	}
}

// runOnce runs the guest of one run and records how its process exited.
// It returns the exit status, or why the process did not run.
func (c *daemonContainer) runOnce(run *containerRun, o runOptions) (int, error) {
	d := c.d
	c.mu.Lock()
	// A guest that has the files of the container ends before its own starts.
	for c.files != nil {
		files := c.files
		c.mu.Unlock()
		<-files
		c.mu.Lock()
	}
	c.run = run
	c.mu.Unlock()
	onStarted := func(g runningGuest) {
		c.mu.Lock()
		run.guest = g
		c.rec.State = containerState{Status: container.StateRunning, StartedAt: time.Now()}
		c.saveLocked()
		c.changedLocked()
		c.eventLocked(events.ActionStart)
		if run.network != nil {
			d.events.publish(events.NetworkEventType, events.ActionConnect, run.network.rec.ID, map[string]string{"name": run.network.rec.Name, "type": run.network.rec.Driver, "container": c.rec.ID})
		}
		health, name := c.rec.Config.Healthcheck, c.rec.Name
		c.health = nil
		checked := health != nil && len(healthCommand(health.Test)) > 0
		if checked {
			c.health = &container.Health{Status: container.Starting, Log: []*container.HealthcheckResult{}}
		}
		c.mu.Unlock()
		close(run.started)
		d.logf("container %s started", name)
		if checked {
			go c.checkHealth(run, *health)
		}
	}
	began := time.Now()
	err := d.run(run.ctx, o, c.output.writer(streamStdout), c.output.writer(streamStderr), onStarted)
	run.closeStdin()
	c.output.endRun()
	c.mu.Lock()
	code := 0
	var failure error
	var status ExitStatus
	select {
	case <-run.started:
	default:
		if err == nil || errors.As(err, &status) {
			// A process that ended before the guest could say that it
			// started ran all the same.
			c.rec.State.StartedAt = began
			c.eventLocked(events.ActionStart)
		}
	}
	switch {
	case err == nil:
	case errors.As(err, &status):
		code = status.ExitCode()
	case run.stopped:
		// A guest that was ended because its process would not stop.
		code = 137
	default:
		failure = err
		code = 128
	}
	if run.network != nil {
		run.network.leave(c.rec.ID)
		d.events.publish(events.NetworkEventType, events.ActionDisconnect, run.network.rec.ID, map[string]string{"name": run.network.rec.Name, "type": run.network.rec.Driver, "container": c.rec.ID})
	}
	select {
	case <-run.started:
	default:
		run.err = failure
		if failure == nil && err != nil {
			run.err = err
		}
		close(run.started)
	}
	c.run = nil
	c.exits++
	c.rec.State.Status = container.StateExited
	c.rec.State.ExitCode = code
	c.rec.State.FinishedAt = time.Now()
	c.rec.State.Error = ""
	if failure != nil {
		c.rec.State.Error = failure.Error()
	}
	if c.health != nil && c.health.Status != container.Unhealthy {
		c.health.Status = container.Unhealthy
	}
	c.saveLocked()
	c.changedLocked()
	c.eventLocked(events.ActionDie, "exitCode", strconv.Itoa(code))
	name := c.rec.Name
	c.mu.Unlock()
	run.cancel()
	close(run.done)
	if failure != nil {
		d.logf("container %s failed: %v", name, failure)
	} else {
		d.logf("container %s exited with code %d", name, code)
	}
	return code, failure
}

// restartPolicy says whether a container restarts after its process exited
// with code, having restarted before as often as restarts says.
func restartPolicy(p container.RestartPolicy, code, restarts int) bool {
	switch p.Name {
	case container.RestartPolicyAlways, container.RestartPolicyUnlessStopped:
		return true
	case container.RestartPolicyOnFailure:
		return code != 0 && (p.MaximumRetryCount == 0 || restarts < p.MaximumRetryCount)
	}
	return false
}

// stop asks the container's process to stop with its stop signal, and after
// timeout seconds, or the container's own time, kills it. A guest whose
// process does not end then ends at once. A stop for the daemon's shutdown
// is not the client's: the restart policy runs the container again with the
// next daemon.
func (c *daemonContainer) stop(ctx context.Context, timeout int, shutdown bool) error {
	c.mu.Lock()
	run, supervised := c.run, c.supervised
	if !shutdown {
		c.rec.State.Stopped = true
		c.saveLocked()
	}
	if c.wake != nil {
		close(c.wake)
		c.wake = nil
	}
	if run == nil {
		c.mu.Unlock()
		if supervised {
			c.waitSupervised(ctx)
			return nil
		}
		return errNotModified
	}
	run.stopped = true
	signal := cmp.Or(c.rec.Config.StopSignal, "SIGTERM")
	grace := 10 * time.Second
	if c.rec.Config.StopTimeout != nil {
		grace = time.Duration(*c.rec.Config.StopTimeout) * time.Second
	}
	if timeout >= 0 {
		grace = time.Duration(timeout) * time.Second
	}
	c.eventLocked(events.ActionKill, "signal", strings.TrimPrefix(signal, "SIG"))
	c.mu.Unlock()
	run.signal(signal)
	if !run.wait(ctx, grace) {
		c.mu.Lock()
		c.eventLocked(events.ActionKill, "signal", "KILL")
		c.mu.Unlock()
		run.signal("SIGKILL")
		if !run.wait(ctx, 5*time.Second) {
			run.cancel()
			run.wait(ctx, -1)
		}
	}
	c.waitSupervised(ctx)
	c.mu.Lock()
	c.eventLocked(events.ActionStop)
	c.mu.Unlock()
	return nil
}

// signal sends a signal to the run's process once it exists.
func (r *containerRun) signal(name string) {
	select {
	case <-r.started:
	case <-r.done:
		return
	}
	if r.guest == nil || !r.guest.signal(name) {
		// A guest that has no process to signal yet, or no longer.
		select {
		case <-r.done:
		default:
			if name == "SIGKILL" || name == "KILL" {
				r.cancel()
			}
		}
	}
}

// wait waits for the run to end, for at most timeout, or without a limit
// for a negative one. It says whether the run has ended.
func (r *containerRun) wait(ctx context.Context, timeout time.Duration) bool {
	var expired <-chan time.Time
	if timeout >= 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		expired = timer.C
	}
	select {
	case <-r.done:
		return true
	case <-expired:
	case <-ctx.Done():
	}
	return false
}

// waitSupervised waits until the container neither runs nor restarts.
func (c *daemonContainer) waitSupervised(ctx context.Context) {
	for {
		c.mu.Lock()
		supervised, changed := c.supervised, c.changed
		c.mu.Unlock()
		if !supervised {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return
		}
	}
}

// kill sends a signal to the container's process.
func (c *daemonContainer) kill(signal string) error {
	if signal == "" {
		signal = "SIGKILL"
	}
	if !strings.HasPrefix(signal, "SIG") {
		if _, err := strconv.Atoi(signal); err != nil {
			signal = "SIG" + signal
		}
	}
	c.mu.Lock()
	run := c.run
	if run == nil {
		c.mu.Unlock()
		return conflict("cannot kill container: %s: container %s is not running", c.rec.Name, c.rec.ID)
	}
	switch strings.TrimPrefix(signal, "SIG") {
	case "KILL", "TERM", "INT", "QUIT", "9", "15", "2", "3":
		run.stopped = true
		c.rec.State.Stopped = true
		c.saveLocked()
	}
	c.eventLocked(events.ActionKill, "signal", strings.TrimPrefix(signal, "SIG"))
	c.mu.Unlock()
	run.signal(signal)
	return nil
}

// removeContainer removes a container, which with force is stopped first:
// its record, its disk and its log.
func (d *daemon) removeContainer(c *daemonContainer, force bool) error {
	c.mu.Lock()
	for !force && c.supervised && c.run == nil && c.rec.State.Status == container.StateExited && !c.gone {
		// Its process has just exited, and whether it restarts is not
		// decided yet.
		changed := c.changed
		c.mu.Unlock()
		<-changed
		c.mu.Lock()
	}
	if c.gone {
		c.mu.Unlock()
		return nil
	}
	if c.supervised && !force {
		c.mu.Unlock()
		return conflict("cannot remove container %q: container is running: stop the container before removing or force remove", "/"+c.rec.Name)
	}
	run := c.run
	if run != nil {
		run.stopped = true
	}
	c.rec.State.Stopped = true
	if c.wake != nil {
		close(c.wake)
		c.wake = nil
	}
	c.mu.Unlock()
	if run != nil {
		run.signal("SIGKILL")
		if !run.wait(context.Background(), 5*time.Second) {
			run.cancel()
		}
	}
	c.waitSupervised(context.Background())
	c.mu.Lock()
	if c.gone {
		c.mu.Unlock()
		return nil
	}
	c.rec.State.Status = container.StateRemoving
	c.saveLocked()
	c.gone = true
	execs := c.execIDs
	c.eventLocked(events.ActionDestroy)
	close(c.removed)
	c.changedLocked()
	c.mu.Unlock()
	c.output.close()
	d.mu.Lock()
	delete(d.containers, c.rec.ID)
	for _, id := range execs {
		delete(d.execs, id)
	}
	d.mu.Unlock()
	os.RemoveAll(c.dir)
	return nil
}

// waitFor waits for the condition of a wait: not-running, the default,
// next-exit or removed. It returns the last exit status and error. The
// client learns that the wait began before it starts the container, so the
// wait is registered before ready is called.
func (c *daemonContainer) waitFor(ctx context.Context, condition string, ready func()) (int, string, error) {
	c.mu.Lock()
	start := c.exits
	c.mu.Unlock()
	ready()
	for {
		c.mu.Lock()
		code, failure, changed, exits := c.rec.State.ExitCode, c.rec.State.Error, c.changed, c.exits
		gone, supervised := c.gone, c.supervised
		c.mu.Unlock()
		switch {
		case gone:
			return code, failure, nil
		case condition == "removed":
		case condition == "next-exit":
			if exits > start {
				return code, failure, nil
			}
		case !supervised:
			return code, failure, nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return 0, "", ctx.Err()
		}
	}
}
