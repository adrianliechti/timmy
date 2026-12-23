package cli

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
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

// containerName matches the name of a container, as Docker's.
var containerName = regexp.MustCompile(`^/?[a-zA-Z0-9][a-zA-Z0-9_.-]+$`)

func (d *daemon) createContainer(w http.ResponseWriter, r *http.Request) error {
	var req container.CreateRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if req.Config == nil {
		return badRequest("config cannot be empty in order to create a container")
	}
	cfg, host := req.Config, req.HostConfig
	if host == nil {
		host = &container.HostConfig{}
	}
	name := strings.TrimPrefix(r.URL.Query().Get("name"), "/")
	if name != "" && !containerName.MatchString(name) {
		return badRequest("Invalid container name (%s), only [a-zA-Z0-9][a-zA-Z0-9_.-] are allowed", name)
	}
	var platform *v1.Platform
	if p := r.URL.Query().Get("platform"); p != "" {
		chosen, err := imagePlatform(p)
		if err != nil {
			return badRequest("%v", err)
		}
		platform = &chosen
	}
	desc, img, err := d.localImage(cfg.Image, platform)
	if err != nil {
		return err
	}
	config, err := img.ConfigFile()
	if err != nil {
		return err
	}
	id := randomID()
	var warnings []string
	mergeImageConfig(cfg, config.Config)
	if cfg.Hostname == "" {
		cfg.Hostname = id[:12]
	}
	if !hostName.MatchString(cfg.Hostname) || len(cfg.Hostname) > 63 {
		return badRequest("invalid hostname %q", cfg.Hostname)
	}
	if len(cfg.Entrypoint) == 0 && len(cfg.Cmd) == 0 {
		return badRequest("no command specified")
	}
	if _, err := hostConfigSize(host); err != nil {
		return badRequest("%v", err)
	}
	if _, _, err := d.containerMounts(host); err != nil {
		return err
	}
	if host.NetworkMode == "" {
		host.NetworkMode = "bridge"
	}
	if _, err := guestCapabilities(host.Privileged, host.CapAdd, host.CapDrop); err != nil {
		return badRequest("%v", err)
	}
	if len(host.Devices) > 0 {
		warnings = append(warnings, "timmy does not pass host devices into a guest")
	}
	networks := map[string]*network.EndpointSettings{}
	mode := string(host.NetworkMode)
	if req.NetworkingConfig != nil {
		for ref, ep := range req.NetworkingConfig.EndpointsConfig {
			n, err := d.findNetwork(ref)
			if err != nil {
				return err
			}
			if ep == nil {
				ep = &network.EndpointSettings{}
			}
			ep.NetworkID = n.rec.ID
			networks[n.rec.Name] = ep
		}
	}
	switch {
	case mode == "host" || mode == "none" || strings.HasPrefix(mode, "container:"):
	default:
		n, err := d.findNetwork(mode)
		if err != nil {
			return err
		}
		if _, ok := networks[n.rec.Name]; !ok {
			networks[n.rec.Name] = &network.EndpointSettings{NetworkID: n.rec.ID}
		}
	}
	if strings.HasPrefix(mode, "container:") {
		return badRequest("timmy cannot share the network of another container: each container has a guest of its own")
	}
	if len(networks) > 1 {
		warnings = append(warnings, "a container of timmy is on one network: the first of its networks")
	}
	rec := containerRecord{
		ID: id, Name: name, Created: time.Now(), Image: cfg.Image, ImageID: desc.Digest.String(),
		Config: cfg, HostConfig: host, Networks: networks,
		State: containerState{Status: container.StateCreated},
	}
	rec.Platform, err = imageVariantPlatform(img)
	if err != nil {
		return err
	}
	d.mu.Lock()
	if rec.Name == "" {
		rec.Name = d.unusedNameLocked()
	}
	for _, other := range d.containers {
		if other.rec.Name == rec.Name {
			d.mu.Unlock()
			return conflict("Conflict. The container name \"/%s\" is already in use by container \"%s\". You have to remove (or rename) that container to be able to reuse that name.", rec.Name, other.rec.ID)
		}
	}
	c, err := d.newContainer(rec)
	if err != nil {
		d.mu.Unlock()
		return err
	}
	d.containers[id] = c
	d.mu.Unlock()
	c.mu.Lock()
	err = c.saveLocked()
	c.eventLocked(events.ActionCreate)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, container.CreateResponse{ID: id, Warnings: append([]string{}, warnings...)})
	return nil
}

// imageVariantPlatform is the platform of an image of one platform.
func imageVariantPlatform(img v1.Image) (v1.Platform, error) {
	config, err := img.ConfigFile()
	if err != nil {
		return v1.Platform{}, err
	}
	return v1.Platform{OS: config.OS, Architecture: config.Architecture, Variant: config.Variant}, nil
}

// mergeImageConfig fills in what a container's configuration leaves to its
// image, as Docker does when it creates one.
func mergeImageConfig(cfg *container.Config, image v1.Config) {
	env := slices.Clone(image.Env)
	for _, entry := range cfg.Env {
		key, _, _ := strings.Cut(entry, "=")
		env = slices.DeleteFunc(env, func(e string) bool { k, _, _ := strings.Cut(e, "="); return k == key })
		env = append(env, entry)
	}
	cfg.Env = env
	if len(cfg.Entrypoint) == 0 && cfg.Entrypoint == nil {
		cfg.Entrypoint = image.Entrypoint
		if len(cfg.Cmd) == 0 {
			cfg.Cmd = image.Cmd
		}
	}
	cfg.WorkingDir = cmp.Or(cfg.WorkingDir, image.WorkingDir)
	cfg.User = cmp.Or(cfg.User, image.User)
	cfg.StopSignal = cmp.Or(cfg.StopSignal, image.StopSignal)
	if len(image.Labels) > 0 {
		labels := maps.Clone(image.Labels)
		maps.Copy(labels, cfg.Labels)
		cfg.Labels = labels
	}
	if cfg.Labels == nil {
		cfg.Labels = map[string]string{}
	}
	for port := range image.ExposedPorts {
		p, err := network.ParsePort(port)
		if err != nil {
			continue
		}
		if cfg.ExposedPorts == nil {
			cfg.ExposedPorts = network.PortSet{}
		}
		cfg.ExposedPorts[p] = struct{}{}
	}
	for target := range image.Volumes {
		if cfg.Volumes == nil {
			cfg.Volumes = map[string]struct{}{}
		}
		cfg.Volumes[target] = struct{}{}
	}
	if len(cfg.Shell) == 0 {
		cfg.Shell = image.Shell
	}
	if len(cfg.OnBuild) == 0 {
		cfg.OnBuild = image.OnBuild
	}
	if h := image.Healthcheck; h != nil {
		if cfg.Healthcheck == nil {
			cfg.Healthcheck = &container.HealthConfig{}
		}
		if len(cfg.Healthcheck.Test) == 0 {
			cfg.Healthcheck.Test = h.Test
		}
		cfg.Healthcheck.Interval = cmp.Or(cfg.Healthcheck.Interval, h.Interval)
		cfg.Healthcheck.Timeout = cmp.Or(cfg.Healthcheck.Timeout, h.Timeout)
		cfg.Healthcheck.StartPeriod = cmp.Or(cfg.Healthcheck.StartPeriod, h.StartPeriod)
		cfg.Healthcheck.Retries = cmp.Or(cfg.Healthcheck.Retries, h.Retries)
	}
}

var (
	nameAdjectives = []string{"brave", "calm", "clever", "eager", "fancy", "gentle", "happy", "jolly", "keen", "lucid", "merry", "nifty", "proud", "quirky", "sharp", "sleepy", "stoic", "sunny", "swift", "tender", "vivid", "witty", "zealous", "bold"}
	nameNouns      = []string{"badger", "beaver", "crane", "dolphin", "falcon", "fox", "gecko", "heron", "ibis", "koala", "lemur", "lynx", "marmot", "newt", "otter", "panda", "quail", "raven", "seal", "tapir", "turtle", "walrus", "wombat", "yak"}
)

// unusedNameLocked makes a name for a container that was given none, as
// Docker does: an adjective and an animal.
func (d *daemon) unusedNameLocked() string {
	for i := 0; ; i++ {
		b := randomID()
		a, _ := strconv.ParseUint(b[:4], 16, 32)
		n, _ := strconv.ParseUint(b[4:8], 16, 32)
		name := nameAdjectives[a%uint64(len(nameAdjectives))] + "_" + nameNouns[n%uint64(len(nameNouns))]
		if i > 10 {
			name += "_" + b[8:12]
		}
		taken := false
		for _, c := range d.containers {
			taken = taken || c.rec.Name == name
		}
		if !taken {
			return name
		}
	}
}

// containers returns the daemon's containers, newest first.
func (d *daemon) containerList() []*daemonContainer {
	d.mu.Lock()
	list := slices.Collect(maps.Values(d.containers))
	d.mu.Unlock()
	slices.SortFunc(list, func(a, b *daemonContainer) int { return b.rec.Created.Compare(a.rec.Created) })
	return list
}

func (d *daemon) listContainers(w http.ResponseWriter, r *http.Request) error {
	f, err := parseFilters(r)
	if err != nil {
		return err
	}
	all := boolParam(r, "all")
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	list := []container.Summary{}
	for _, c := range d.containerList() {
		c.mu.Lock()
		s := c.summaryLocked()
		ok := (all || s.State == container.StateRunning || s.State == container.StateRestarting || len(f["status"]) > 0) && c.matchLocked(f, s)
		c.mu.Unlock()
		if ok {
			list = append(list, s)
		}
		if limit > 0 && len(list) == limit {
			break
		}
	}
	writeJSON(w, http.StatusOK, list)
	return nil
}

// matchLocked applies the filters of a list of containers.
func (c *daemonContainer) matchLocked(f filters, s container.Summary) bool {
	rec := c.rec
	health := string(container.NoHealthcheck)
	if c.health != nil {
		health = string(c.health.Status)
	}
	return f.match("id", func(v string) bool { return strings.HasPrefix(rec.ID, v) }) &&
		f.match("name", func(v string) bool {
			re, err := regexp.Compile(strings.TrimPrefix(v, "/"))
			return strings.Contains(rec.Name, strings.TrimPrefix(v, "/")) || (err == nil && re.MatchString(rec.Name))
		}) &&
		f.match("status", func(v string) bool { return string(s.State) == v }) &&
		f.match("exited", func(v string) bool {
			return s.State == container.StateExited && strconv.Itoa(rec.State.ExitCode) == v
		}) &&
		f.match("ancestor", func(v string) bool {
			ref, err := localReference(v)
			return rec.Image == v || (err == nil && (ref == rec.Image || mustLocalReference(rec.Image) == ref)) || strings.HasPrefix(strings.TrimPrefix(rec.ImageID, "sha256:"), strings.TrimPrefix(v, "sha256:"))
		}) &&
		f.match("network", func(v string) bool {
			for name, ep := range rec.Networks {
				if name == v || strings.HasPrefix(ep.NetworkID, v) {
					return true
				}
			}
			return string(rec.HostConfig.NetworkMode) == v
		}) &&
		f.match("volume", func(v string) bool {
			for _, m := range s.Mounts {
				if m.Name == v || m.Destination == v || m.Source == v {
					return true
				}
			}
			return false
		}) &&
		f.match("health", func(v string) bool { return health == v }) &&
		f.match("is-task", func(v string) bool { return v == "false" }) &&
		f.labels(rec.Config.Labels)
}

func mustLocalReference(s string) string {
	ref, err := localReference(s)
	if err != nil {
		return s
	}
	return ref
}

// statusLocked is the state of a container as a list says it: Up 5 minutes,
// Exited (0) 2 hours ago.
func (c *daemonContainer) statusLocked() string {
	st := c.rec.State
	switch st.Status {
	case container.StateRunning:
		status := "Up " + units.HumanDuration(time.Since(st.StartedAt))
		if c.health != nil {
			switch c.health.Status {
			case container.Starting:
				status += " (health: starting)"
			default:
				status += " (" + string(c.health.Status) + ")"
			}
		}
		return status
	case container.StateRestarting:
		return fmt.Sprintf("Restarting (%d) %s ago", st.ExitCode, units.HumanDuration(time.Since(st.FinishedAt)))
	case container.StateExited:
		if st.FinishedAt.IsZero() {
			return "Exited"
		}
		return fmt.Sprintf("Exited (%d) %s ago", st.ExitCode, units.HumanDuration(time.Since(st.FinishedAt)))
	case container.StateRemoving:
		return "Removal In Progress"
	}
	return "Created"
}

func (c *daemonContainer) commandLocked() []string {
	return append(slices.Clone(c.rec.Config.Entrypoint), c.rec.Config.Cmd...)
}

func (c *daemonContainer) summaryLocked() container.Summary {
	rec := c.rec
	s := container.Summary{
		ID: rec.ID, Names: []string{"/" + rec.Name}, Image: rec.Image, ImageID: rec.ImageID,
		Command: strings.Join(c.commandLocked(), " "), Created: rec.Created.Unix(),
		Labels: cloneMap(rec.Config.Labels), State: rec.State.Status, Status: c.statusLocked(),
		Ports: []container.PortSummary{}, Mounts: c.mountsLocked(),
		NetworkSettings: &container.NetworkSettingsSummary{Networks: c.networksLocked()},
	}
	s.HostConfig.NetworkMode = string(rec.HostConfig.NetworkMode)
	if c.health != nil {
		s.Health = &container.HealthSummary{Status: c.health.Status, FailingStreak: c.health.FailingStreak}
	}
	ports := c.portsLocked()
	for _, port := range slices.SortedFunc(maps.Keys(ports), func(a, b network.Port) int { return cmp.Compare(a.Num(), b.Num()) }) {
		if len(ports[port]) == 0 {
			s.Ports = append(s.Ports, container.PortSummary{PrivatePort: port.Num(), Type: string(port.Proto())})
		}
		for _, b := range ports[port] {
			public, _ := strconv.ParseUint(b.HostPort, 10, 16)
			s.Ports = append(s.Ports, container.PortSummary{IP: b.HostIP, PrivatePort: port.Num(), PublicPort: uint16(public), Type: string(port.Proto())})
		}
	}
	return s
}

// portsLocked are the ports that the container exposes, each with where it
// is published while it runs.
func (c *daemonContainer) portsLocked() network.PortMap {
	ports := network.PortMap{}
	for port := range c.rec.Config.ExposedPorts {
		ports[port] = nil
	}
	if c.run != nil {
		for port, bindings := range c.run.ports {
			ports[port] = bindings
		}
	}
	return ports
}

// networksLocked are the container's networks, with its address on the one
// that its guest is on while it runs.
func (c *daemonContainer) networksLocked() map[string]*network.EndpointSettings {
	networks := map[string]*network.EndpointSettings{}
	mode := string(c.rec.HostConfig.NetworkMode)
	if mode == "host" || mode == "none" {
		networks[mode] = &network.EndpointSettings{NetworkID: builtinNetworkID(mode)}
	}
	for name, ep := range c.rec.Networks {
		e := *ep
		e.Aliases = slices.Clone(ep.Aliases)
		networks[name] = &e
	}
	if run := c.run; run != nil && run.member != nil {
		e := networks[run.network.rec.Name]
		if e == nil {
			e = &network.EndpointSettings{NetworkID: run.network.rec.ID}
			networks[run.network.rec.Name] = e
		}
		e.EndpointID = run.member.endpoint
		e.Gateway = netip.MustParseAddr(roomette.GatewayIP)
		if ip, err := netip.ParseAddr(run.member.link.IP()); err == nil {
			e.IPAddress, e.IPPrefixLen = ip, networkPrefix
		}
		if ip, err := netip.ParseAddr(run.member.link.IPv6()); err == nil {
			e.GlobalIPv6Address, e.GlobalIPv6PrefixLen = ip, 64
		}
		e.DNSNames = slices.Clone(run.member.names)
	}
	return networks
}

func (c *daemonContainer) mountsLocked() []container.MountPoint {
	host := c.rec.HostConfig
	mounts := []container.MountPoint{}
	volumes, tmpfs, _ := c.d.containerMounts(host)
	for _, v := range volumes {
		m := container.MountPoint{Type: mount.TypeBind, Source: v.source, Destination: v.target, RW: !v.readonly, Mode: "rw"}
		if v.readonly {
			m.Mode = "ro"
		}
		if v.named {
			m.Type, m.Name, m.Driver, m.Source = mount.TypeVolume, v.source, "local", filepath.Join(c.d.volumesDir(), v.source)
			m.Mode = "z"
		} else {
			m.Propagation = mount.PropagationRPrivate
		}
		mounts = append(mounts, m)
	}
	for _, t := range tmpfs {
		mounts = append(mounts, container.MountPoint{Type: mount.TypeTmpfs, Destination: t.target, RW: !slices.Contains(t.options, "ro")})
	}
	return mounts
}

func (c *daemonContainer) inspectLocked() container.InspectResponse {
	rec := c.rec
	command := c.commandLocked()
	var path string
	var args []string
	if len(command) > 0 {
		path, args = command[0], command[1:]
	}
	st := rec.State
	state := &container.State{
		Status: st.Status, Running: st.Status == container.StateRunning, Restarting: st.Status == container.StateRestarting,
		ExitCode: st.ExitCode, Error: st.Error, StartedAt: dockerTime(st.StartedAt), FinishedAt: dockerTime(st.FinishedAt),
	}
	if state.Running {
		// The guest runs in the daemon's process.
		state.Pid = os.Getpid()
	}
	if c.health != nil {
		h := *c.health
		h.Log = slices.Clone(h.Log)
		state.Health = &h
	}
	host := *rec.HostConfig
	return container.InspectResponse{
		ID: rec.ID, Created: dockerTime(rec.Created), Path: path, Args: append([]string{}, args...), State: state,
		Image: rec.ImageID, LogPath: filepath.Join(c.dir, "log"), Name: "/" + rec.Name, RestartCount: rec.RestartCount,
		Driver: "timmy", Platform: rec.Platform.OS, ExecIDs: slices.Clone(c.execIDs), HostConfig: &host,
		Mounts: c.mountsLocked(), Config: rec.Config,
		NetworkSettings: &container.NetworkSettings{Ports: c.portsLocked(), Networks: c.networksLocked()},
	}
}

func (d *daemon) inspectContainer(w http.ResponseWriter, r *http.Request) error {
	c, err := d.findContainer(r.PathValue("id"))
	if err != nil {
		return err
	}
	c.mu.Lock()
	i := c.inspectLocked()
	c.mu.Unlock()
	writeJSON(w, http.StatusOK, i)
	return nil
}

func (d *daemon) startContainer(w http.ResponseWriter, r *http.Request) error {
	c, err := d.findContainer(r.PathValue("id"))
	if err != nil {
		return err
	}
	discardBody(r)
	if err := c.start(r.Context()); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// timeoutParam reads the seconds of t or timeout, or -1 for none.
func timeoutParam(r *http.Request) int {
	q := r.URL.Query()
	if s := cmp.Or(q.Get("t"), q.Get("timeout")); s != "" {
		if n, err := strconv.Atoi(s); err == nil {
			return n
		}
	}
	return -1
}

func (d *daemon) stopContainer(w http.ResponseWriter, r *http.Request) error {
	c, err := d.findContainer(r.PathValue("id"))
	if err != nil {
		return err
	}
	if s := r.URL.Query().Get("signal"); s != "" {
		c.mu.Lock()
		c.rec.Config.StopSignal = s
		c.mu.Unlock()
	}
	if err := c.stop(r.Context(), timeoutParam(r), false); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (d *daemon) restartContainer(w http.ResponseWriter, r *http.Request) error {
	c, err := d.findContainer(r.PathValue("id"))
	if err != nil {
		return err
	}
	if err := c.stop(r.Context(), timeoutParam(r), false); err != nil && !errors.Is(err, errNotModified) {
		return err
	}
	if err := c.start(r.Context()); err != nil && !errors.Is(err, errNotModified) {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (d *daemon) killContainer(w http.ResponseWriter, r *http.Request) error {
	c, err := d.findContainer(r.PathValue("id"))
	if err != nil {
		return err
	}
	if err := c.kill(r.URL.Query().Get("signal")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (d *daemon) removeContainerRequest(w http.ResponseWriter, r *http.Request) error {
	c, err := d.findContainer(r.PathValue("id"))
	if err != nil {
		return err
	}
	if err := d.removeContainer(c, boolParam(r, "force")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (d *daemon) pruneContainers(w http.ResponseWriter, r *http.Request) error {
	f, err := parseFilters(r)
	if err != nil {
		return err
	}
	report := container.PruneReport{ContainersDeleted: []string{}}
	for _, c := range d.containerList() {
		c.mu.Lock()
		ok := !c.supervised && f.labels(c.rec.Config.Labels)
		id := c.rec.ID
		c.mu.Unlock()
		if ok && d.removeContainer(c, false) == nil {
			report.ContainersDeleted = append(report.ContainersDeleted, id)
		}
	}
	writeJSON(w, http.StatusOK, report)
	return nil
}

func (d *daemon) renameContainer(w http.ResponseWriter, r *http.Request) error {
	c, err := d.findContainer(r.PathValue("id"))
	if err != nil {
		return err
	}
	name := strings.TrimPrefix(r.URL.Query().Get("name"), "/")
	if !containerName.MatchString(name) {
		return badRequest("Invalid container name (%s), only [a-zA-Z0-9][a-zA-Z0-9_.-] are allowed", name)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	d.mu.Lock()
	for _, other := range d.containers {
		if other != c && other.rec.Name == name {
			d.mu.Unlock()
			return conflict("Conflict. The container name \"/%s\" is already in use by container \"%s\"", name, other.rec.ID)
		}
	}
	old := c.rec.Name
	c.rec.Name = name
	d.mu.Unlock()
	c.saveLocked()
	c.eventLocked(events.ActionRename, "oldName", "/"+old)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (d *daemon) waitContainer(w http.ResponseWriter, r *http.Request) error {
	c, err := d.findContainer(r.PathValue("id"))
	if err != nil {
		return err
	}
	condition := cmp.Or(r.URL.Query().Get("condition"), "not-running")
	switch condition {
	case "not-running", "next-exit", "removed":
	default:
		return badRequest("invalid condition %q", condition)
	}
	code, failure, err := c.waitFor(r.Context(), condition, func() {
		// The client starts the container once it knows that the wait has
		// begun.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		http.NewResponseController(w).Flush()
	})
	if err != nil {
		return nil
	}
	resp := container.WaitResponse{StatusCode: int64(code)}
	if failure != "" {
		resp.Error = &container.WaitExitError{Message: failure}
	}
	return jsonEncode(w, resp)
}

func (d *daemon) resizeContainer(w http.ResponseWriter, r *http.Request) error {
	c, err := d.findContainer(r.PathValue("id"))
	if err != nil {
		return err
	}
	size, err := sizeParams(r)
	if err != nil {
		return err
	}
	c.mu.Lock()
	run := c.run
	c.mu.Unlock()
	if run == nil {
		return conflict("container %s is not running", c.id())
	}
	sendSize(run.resize, size)
	w.WriteHeader(http.StatusOK)
	return nil
}

// sizeParams reads the h and w of a resize.
func sizeParams(r *http.Request) (specs.Box, error) {
	h, err1 := strconv.ParseUint(r.URL.Query().Get("h"), 10, 16)
	w, err2 := strconv.ParseUint(r.URL.Query().Get("w"), 10, 16)
	if err1 != nil || err2 != nil {
		return specs.Box{}, badRequest("invalid terminal size")
	}
	return specs.Box{Height: uint(h), Width: uint(w)}, nil
}

// sendSize passes on the latest size, in place of one that is not taken yet.
func sendSize(sizes chan specs.Box, size specs.Box) {
	for {
		select {
		case sizes <- size:
			return
		default:
		}
		select {
		case <-sizes:
		default:
		}
	}
}

func jsonEncode(w io.Writer, v any) error {
	enc := jsonEncoder(w)
	return enc.Encode(v)
}

// attachContainer streams a container's output to a client, and the client's
// input to the container, from its next run on or the one that runs.
func (d *daemon) attachContainer(w http.ResponseWriter, r *http.Request) error {
	c, err := d.findContainer(r.PathValue("id"))
	if err != nil {
		return err
	}
	c.mu.Lock()
	tty, openStdin, stdinOnce := c.rec.Config.Tty, c.rec.Config.OpenStdin, c.rec.Config.StdinOnce
	c.mu.Unlock()
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return err
	}
	defer conn.Close()
	out := &gate{open: make(chan struct{}), w: conn}
	stdout, stderr := streams(out, tty)
	a := &attachment{done: make(chan struct{})}
	if boolParam(r, "stdout") {
		a.stdout = stdout
	}
	if boolParam(r, "stderr") {
		a.stderr = stderr
	}
	logs, stream := boolParam(r, "logs"), boolParam(r, "stream")
	if stream && !logs {
		// The client starts the container once it has the answer: the
		// output that follows reaches it from then on, which it holds
		// back until the answer is out.
		c.output.attach(a)
		defer c.output.detach(a)
	}
	err = answerHijack(rw.Writer, r, tty)
	close(out.open)
	if err != nil {
		return nil
	}
	input := rw.Reader
	if logs {
		c.output.read(r.Context(), logOptions{tail: -1}, func(rec logRecord) error {
			w := a.stdout
			if rec.stream == streamStderr {
				w = a.stderr
			}
			if w == nil {
				return nil
			}
			_, err := w.Write(rec.data)
			return err
		})
	}
	if !stream {
		return nil
	}
	if logs {
		c.output.attach(a)
		defer c.output.detach(a)
	}
	c.mu.Lock()
	c.eventLocked(events.ActionAttach)
	c.mu.Unlock()
	if boolParam(r, "stdin") && openStdin {
		go c.feedStdin(input, stdinOnce, a.done)
	}
	select {
	case <-a.done:
	case <-d.ctx.Done():
	}
	return nil
}

// feedStdin copies a client's input to the container's run, the next one
// for a container that does not run yet.
func (c *daemonContainer) feedStdin(input *bufio.Reader, once bool, done <-chan struct{}) {
	var run *containerRun
	for run == nil {
		c.mu.Lock()
		run, changed := c.run, c.changed
		c.mu.Unlock()
		if run != nil && run.stdin != nil {
			_, err := io.Copy(run.stdin, input)
			if once || err == nil && once {
				run.closeStdin()
			}
			return
		}
		select {
		case <-changed:
		case <-done:
			return
		}
	}
}

func (d *daemon) containerLogs(w http.ResponseWriter, r *http.Request) error {
	c, err := d.findContainer(r.PathValue("id"))
	if err != nil {
		return err
	}
	q := r.URL.Query()
	stdout, stderr := boolParam(r, "stdout"), boolParam(r, "stderr")
	if !stdout && !stderr {
		return badRequest("you must choose at least one stream")
	}
	opts := logOptions{tail: -1, follow: boolParam(r, "follow")}
	if opts.since, err = parseEventTime(q.Get("since")); err != nil {
		return err
	}
	if opts.until, err = parseEventTime(q.Get("until")); err != nil {
		return err
	}
	if tail := q.Get("tail"); tail != "" && tail != "all" {
		if opts.tail, err = strconv.Atoi(tail); err != nil {
			return badRequest("invalid tail %q", tail)
		}
	}
	timestamps := boolParam(r, "timestamps")
	c.mu.Lock()
	tty := c.rec.Config.Tty
	running := make(chan struct{})
	if c.run != nil {
		running = c.run.done
	} else {
		close(running)
	}
	c.mu.Unlock()
	if tty {
		w.Header().Set("Content-Type", rawStream)
	} else {
		w.Header().Set("Content-Type", multiplexedStream)
	}
	w.WriteHeader(http.StatusOK)
	out := newFlushWriter(w)
	out.rc.Flush()
	o, e := streams(out, tty)
	opts.running = running
	return c.output.read(r.Context(), opts, func(rec logRecord) error {
		dst := o
		if rec.stream == streamStderr {
			if !stderr {
				return nil
			}
			dst = e
		} else if !stdout {
			return nil
		}
		data := rec.data
		if timestamps {
			data = append([]byte(rec.time.UTC().Format(time.RFC3339Nano)+" "), data...)
		}
		_, err := dst.Write(data)
		return err
	})
}

// topContainer lists the processes of a container: those of its guest that
// share the PID namespace of its process.
func (d *daemon) topContainer(w http.ResponseWriter, r *http.Request) error {
	c, err := d.findContainer(r.PathValue("id"))
	if err != nil {
		return err
	}
	c.mu.Lock()
	run := c.run
	c.mu.Unlock()
	if run == nil || run.guest == nil {
		return conflict("container %s is not running", c.id())
	}
	var out strings.Builder
	script := `ns=$(readlink /proc/$TIMMY_PID/ns/pid); for p in /proc/[0-9]*; do [ "$(readlink $p/ns/pid 2>/dev/null)" = "$ns" ] || continue; printf '%s\t%s\t%s\n' "${p#/proc/}" "$(stat -c %u $p)" "$(tr '\0' ' ' <$p/cmdline)"; done`
	if _, err := run.guest.exec(r.Context(), guestProcess{command: script, stdout: &out}); err != nil {
		return err
	}
	top := container.TopResponse{Titles: []string{"PID", "UID", "CMD"}, Processes: [][]string{}}
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if fields := strings.SplitN(line, "\t", 3); len(fields) == 3 {
			top.Processes = append(top.Processes, []string{fields[0], fields[1], strings.TrimSpace(fields[2])})
		}
	}
	writeJSON(w, http.StatusOK, top)
	return nil
}

// containerStats answers with what timmy knows of a container's use of its
// guest, which is little: the CPUs and the memory that it has.
func (d *daemon) containerStats(w http.ResponseWriter, r *http.Request) error {
	c, err := d.findContainer(r.PathValue("id"))
	if err != nil {
		return err
	}
	c.mu.Lock()
	size, _ := hostConfigSize(c.rec.HostConfig)
	name, id, running := c.rec.Name, c.rec.ID, c.run != nil
	c.mu.Unlock()
	size = size.or(containerSize)
	stats := container.StatsResponse{Name: "/" + name, ID: id, Read: time.Now(), OSType: "linux"}
	if running {
		stats.CPUStats.OnlineCPUs = uint32(size.cpus)
		stats.MemoryStats.Limit = uint64(size.memory)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	enc := jsonEncoder(newFlushWriter(w))
	// Stats stream unless the client says otherwise.
	if r.URL.Query().Get("stream") != "" && !boolParam(r, "stream") || boolParam(r, "one-shot") {
		return enc.Encode(stats)
	}
	for {
		if err := enc.Encode(stats); err != nil {
			return nil
		}
		select {
		case <-r.Context().Done():
			return nil
		case <-time.After(time.Second):
		}
		stats.PreRead, stats.Read = stats.Read, time.Now()
	}
}

// waitStarted waits for the run to have its process, and returns its guest,
// or nil for a run that ended before.
func (r *containerRun) waitStarted(ctx context.Context) runningGuest {
	select {
	case <-r.started:
		return r.guest
	case <-ctx.Done():
		return nil
	}
}
