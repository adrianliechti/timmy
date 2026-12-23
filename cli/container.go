package cli

import (
	"bufio"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/adrianliechti/roomette"
	"github.com/adrianliechti/roomette/vsock"
	"github.com/adrianliechti/timmy/internal/share"
	"github.com/gofrs/flock"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

//go:embed container.sh
var containerScript string

// volumeTimeout is for how long a guest's kernel trusts what the host said
// about a file of a volume before it asks again. What the host's programs or
// another container change shows up within that time.
const volumeTimeout = time.Second

func (cmd Command) runContainer(ctx context.Context, o runOptions) error {
	var tty terminal
	if o.tty {
		tty = hostTerminal(cmd.Stdin, cmd.Stdout, o.interactive)
		if o.interactive && tty == nil {
			return errors.New("interactive TTY mode requires terminal input; use -i for piped input")
		}
	}
	state, err := stateDir()
	if err != nil {
		return err
	}
	if err = os.MkdirAll(state, 0700); err != nil {
		return err
	}
	// The network is the container's way out and has its published ports.
	// A container that is asked to stop keeps it for its grace period. A
	// service of compose run comes with its part in its project's network,
	// which has its ports already and outlasts its restarts.
	netw := o.network
	if netw == nil && !o.offline {
		if netw, err = roomette.NewNetworkWithPolicy(context.WithoutCancel(ctx), o.policy); err != nil {
			return err
		}
		defer netw.Close()
		for _, port := range o.ports {
			if err = netw.Publish(port.protocol, port.address, port.guest); err != nil {
				return err
			}
		}
	}
	// The host and the guest's scripts talk over streams of their own, with
	// no address and no network between them.
	sockets := vsock.New()
	defer sockets.Close()
	img, err := cmd.resolveRunImage(ctx, state, o)
	if err != nil {
		return fmt.Errorf("resolve %s for %s: %w", o.image, o.platform.String(), err)
	}
	config, err := img.ConfigFile()
	if err != nil {
		return err
	}
	if variant, other := otherVariant(img, o.platform); other {
		fmt.Fprintf(cmd.Stderr, "%s has no %s variant, running %s\n", familiarImage(o.image), o.platform.String(), variant.String())
	}
	tmp, err := os.MkdirTemp(state, ".run-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	var disks guestDisks
	defer disks.close()
	kernel, err := disks.boot()
	if err != nil {
		return err
	}
	// The container starts from the image's disk, and writes to a delta of
	// its own over it. A container of the daemon keeps its delta, and a
	// link to the image's disk, in a directory of its own.
	dir := cmp.Or(o.dir, tmp)
	var image string
	var accounts imageAccounts
	if o.dir != "" {
		image, accounts, err = cmd.keptRootfs(ctx, state, img, o.dir, tmp)
	} else {
		image, accounts, err = cmd.rootfsDisk(ctx, state, img, tmp)
	}
	if err != nil {
		return err
	}
	spec, err := containerSpec(config.Config, o, accounts)
	if err != nil {
		return err
	}
	root, closeRoot, err := rootfsOverlay(image, filepath.Join(dir, "rootfs.delta"), o.dir != "")
	if err != nil {
		return err
	}
	defer closeRoot()
	disks = append(disks, root)
	// Keep output configured until both guest streams have drained, even if
	// stdin finishes first.
	if o.tty {
		restore, err := enableTerminalOutput(cmd.Stdout)
		if err != nil {
			return fmt.Errorf("set terminal output mode: %w", err)
		}
		defer restore()
	}
	// A container that is asked to stop outlives ctx by its grace period.
	guestCtx := ctx
	if o.stopGrace > 0 {
		guestCtx = context.WithoutCancel(ctx)
	}
	serviceCtx, stop := context.WithCancelCause(guestCtx)
	services := guestServices{ctx: serviceCtx, cancel: stop, sockets: sockets, started: o.started}
	defer func() { stop(nil); services.close() }()
	if o.stopGrace > 0 {
		signal := cmp.Or(o.stopSignal, config.Config.StopSignal, "SIGTERM")
		release := context.AfterFunc(ctx, func() {
			// There is nothing to wait for before the container's process exists.
			if services.requestStop(signal) {
				select {
				case <-serviceCtx.Done():
					return
				case <-time.After(o.stopGrace):
				}
			}
			stop(context.Cause(ctx))
		})
		defer release()
	}
	files := containerInitFiles()
	var setup strings.Builder
	if o.offline {
		// A guest without a network has no servers of names either, but
		// the container has the file, as in Docker.
		setup.WriteString("[ -e /etc/resolv.conf ] || : >/etc/resolv.conf\n")
	}
	if len(o.hosts) > 0 {
		files["timmy-hosts"] = []byte(strings.Join(o.hosts, "\n") + "\n")
		setup.WriteString("cat /run/kw-lower/timmy-hosts >>/etc/hosts\n")
	}
	status, err := services.attachOutput(cmd.Stdout, cmd.Stderr)
	if err != nil {
		return err
	}
	mountFiles(o.files, files, spec, &setup)
	volumes, socketsToMount := o.daemon.splitVolumes(o.volumes)
	var relay string
	if len(socketsToMount) > 0 {
		if relay, err = services.mountDockerSocket(state, o.daemon, socketsToMount, spec); err != nil {
			return err
		}
	}
	if err = services.mountVolumes(state, volumes, spec, &setup); err != nil {
		return err
	}
	if err = services.attachInput(o, cmd.Stdin, tty, spec, &setup); err != nil {
		return err
	}
	if o.attach != nil {
		o.attach(&services, spec, accounts)
	}
	data, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	files["timmy-spec"] = data
	files["timmy-container"] = []byte("set -eu\n" + setup.String() + containerScript)
	// The script runs with its streams to the host open, as the file
	// descriptors that it uses them by.
	files["timmy-job"] = []byte(relay + "exec kwbox vsock open " + strings.Join(services.streams, " ") + " -- /bin/bash /run/kw-lower/timmy-container\n")
	log, err := os.Create(filepath.Join(tmp, "boot.log"))
	if err != nil {
		return err
	}
	defer log.Close()
	size := o.size.or(containerSize)
	err = roomette.Run(serviceCtx, roomette.Config{Kernel: kernel, Console: log, Disks: disks, Network: netw, Loopback: o.loopback, Sockets: sockets,
		Shares: services.mounts, InitFiles: files, CPUs: size.cpus, Memory: size.memory})
	if cause := context.Cause(serviceCtx); cause != nil {
		return cause
	}
	stop(nil)
	if err == nil {
		err = <-status
		var exit ExitStatus
		if err == nil || errors.As(err, &exit) {
			return err
		}
	}
	info, e := log.Stat()
	if e == nil {
		buf := make([]byte, min(info.Size(), 8192))
		log.ReadAt(buf, info.Size()-int64(len(buf)))
		fmt.Fprint(cmd.Stderr, string(buf))
	}
	return fmt.Errorf("container guest stopped before reporting its exit status: %v", err)
}

// proxyEnv is the host's proxy servers as variables of the container, with
// the names in direct among those that the container reaches without them.
func proxyEnv(environ, direct []string) []string {
	env := roomette.Proxies(environ)
	for i, entry := range env {
		// A list of * alone has every name already.
		if name, list, _ := strings.Cut(entry, "="); strings.EqualFold(name, "no_proxy") && list != "*" && len(direct) > 0 {
			env[i] = name + "=" + list + "," + strings.Join(direct, ",")
		}
	}
	return env
}

func containerEnv(image, overrides []string, tty bool) []string {
	env := []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	if tty {
		env = append(env, "TERM=xterm")
	}
	env = append(env, image...)
	env = append(env, overrides...)

	// The last occurrence wins. A bare name removes an earlier assignment.
	last := make(map[string]int, len(env))
	for i, entry := range env {
		key, _, _ := strings.Cut(entry, "=")
		last[key] = i
	}
	result := env[:0]
	for i, entry := range env {
		key, _, assigned := strings.Cut(entry, "=")
		if assigned && last[key] == i {
			result = append(result, entry)
		}
	}
	return result
}

func containerSpec(c v1.Config, o runOptions, accounts imageAccounts) (*specs.Spec, error) {
	cmd := c.Cmd
	if o.entrypoint != nil {
		c.Entrypoint = o.entrypoint
		cmd = nil
	}
	if len(o.command) > 0 {
		cmd = o.command
	}
	args := append(append([]string{}, c.Entrypoint...), cmd...)
	if len(args) == 0 {
		return nil, errors.New("image has no default command, supply a command after the image name")
	}
	if o.init {
		args = append([]string{initPath, "--"}, args...)
		for _, target := range mountTargets(o) {
			if target == initPath || strings.HasPrefix(initPath, target+"/") {
				return nil, fmt.Errorf("init needs %s, which the mount at %s covers", initPath, target)
			}
		}
	}
	working := c.WorkingDir
	if o.workdir != "" {
		working = path.Clean(o.workdir)
	}
	if working == "" {
		working = "/"
	}
	if o.user != "" {
		c.User = o.user
	}
	id, err := accounts.user(c.User)
	if err != nil {
		return nil, err
	}
	caps, err := guestCapabilities(o.privileged, o.capAdd, o.capDrop)
	if err != nil {
		return nil, err
	}
	sysfs := []string{"nosuid", "noexec", "nodev"}
	if !o.privileged {
		sysfs = append(sysfs, "ro")
	}
	// A restricted container gets only proxies explicitly set in the
	// image or by its caller. The host's proxy may be on its loopback.
	env := c.Env
	if o.policy == roomette.NetworkDefault {
		env = append(proxyEnv(os.Environ(), o.direct), env...)
	}
	spec := &specs.Spec{
		Version:  specs.Version,
		Root:     &specs.Root{Path: "rootfs", Readonly: o.readOnly},
		Hostname: cmp.Or(o.hostname, "timmy"),
		Process: &specs.Process{
			Args: args, Env: containerEnv(env, o.env, o.tty), Cwd: working, User: id,
			Capabilities:    processCapabilities(id.UID, caps),
			NoNewPrivileges: !o.privileged,
		},
		Mounts: []specs.Mount{
			{Destination: "/proc", Type: "proc", Source: "proc", Options: []string{"nosuid", "noexec", "nodev"}},
			{Destination: "/dev", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "mode=755"}},
			{Destination: "/dev/pts", Type: "devpts", Source: "devpts", Options: []string{"nosuid", "noexec", "newinstance", "ptmxmode=0666", "mode=0620"}},
			{Destination: "/dev/shm", Type: "tmpfs", Source: "shm", Options: []string{"nosuid", "noexec", "nodev", "mode=1777"}},
			{Destination: "/sys", Type: "sysfs", Source: "sysfs", Options: sysfs},
			{Destination: "/etc/resolv.conf", Type: "bind", Source: "/etc/resolv.conf", Options: []string{"bind", "ro"}},
			{Destination: "/etc/hosts", Type: "bind", Source: "/etc/hosts", Options: []string{"bind", "ro"}},
		},
		Linux: &specs.Linux{
			Namespaces:    []specs.LinuxNamespace{{Type: specs.MountNamespace}, {Type: specs.UTSNamespace}, {Type: specs.IPCNamespace}, {Type: specs.PIDNamespace}},
			MaskedPaths:   []string{"/proc/kcore", "/proc/keys", "/proc/timer_list"},
			ReadonlyPaths: []string{"/proc/sys", "/proc/sysrq-trigger"},
		},
	}
	if o.privileged {
		// A runtime such as BuildKit can set up its own mounts and cgroups
		// inside this guest. It has the same private /dev as any container.
		spec.Linux.MaskedPaths, spec.Linux.ReadonlyPaths = nil, nil
		spec.Mounts = append(spec.Mounts, specs.Mount{Destination: "/sys/fs/cgroup", Type: "cgroup", Source: "cgroup", Options: []string{"nosuid", "noexec", "nodev"}})
	}
	tmpfs := o.tmpfs
	if o.readOnly {
		// Docker mounts a volume at each of the image's, which a read-only
		// root leaves writable. Here it is a copy in memory.
		mounted := mountTargets(o)
		for _, target := range slices.Sorted(maps.Keys(c.Volumes)) {
			if target = path.Clean(target); path.IsAbs(target) && target != "/" && !slices.Contains(mounted, target) {
				tmpfs = append(tmpfs, writableCopy(target))
			}
		}
	}
	for _, t := range tmpfs {
		spec.Mounts = append(spec.Mounts, specs.Mount{Destination: t.target, Type: "tmpfs", Source: "tmpfs", Options: tmpfsOptions(t.options)})
	}
	if o.init {
		// The guest's tini is static, so it runs in any image.
		spec.Mounts = append(spec.Mounts, specs.Mount{Destination: initPath, Type: "bind", Source: "/sbin/tini-static", Options: []string{"bind", "ro", "nosuid", "nodev"}})
	}
	return spec, nil
}

// tmpfsOptions adds to the options of a tmpfs those of Docker, nosuid, nodev
// and noexec, unless they ask for suid, dev or exec. crun does not let a later
// option undo an earlier one.
func tmpfsOptions(given []string) []string {
	var options []string
	for _, flag := range []string{"suid", "dev", "exec"} {
		if !slices.Contains(given, flag) {
			options = append(options, "no"+flag)
		}
	}
	for _, option := range given {
		if option != "suid" && option != "dev" && option != "exec" {
			options = append(options, option)
		}
	}
	return options
}

// initPath is where run --init puts the init process in the container. The
// container's /dev is a file system of its own, so that the mount point is
// never made in a directory that the user mounts.
const initPath = "/dev/timmy-init"

// writableCopy is a tmpfs at target that starts with the files of the image
// there, as an anonymous volume of Docker does.
func writableCopy(target string) tmpfsMount {
	return tmpfsMount{target: target, options: []string{"exec", "tmpcopyup"}}
}

// mountTargets returns where the user's mounts go in the container.
func mountTargets(o runOptions) []string {
	var targets []string
	for _, v := range o.volumes {
		targets = append(targets, v.target)
	}
	for _, t := range o.tmpfs {
		targets = append(targets, t.target)
	}
	for _, f := range o.files {
		targets = append(targets, f.target)
	}
	return targets
}

type guestServices struct {
	ctx     context.Context
	cancel  context.CancelCauseFunc
	sockets *vsock.Device
	// streams is what the guest's script has open when it starts: file
	// descriptors that are streams to ports of the host ("3=1024").
	streams []string
	pending []<-chan error
	// mounts is the volumes as the guest's shares, and shares what serves
	// them.
	mounts  []roomette.Share
	shares  []*share.Share
	volumes []*flock.Flock // The locks of the named volumes, shared with other containers.
	fills   []*flock.Flock // The locks of the volumes that the guest fills.
	started func()         // Called when the guest reports the container's process.

	// The status connection also carries a stop request to the guest, from
	// when the container's process exists until it has exited.
	mu      sync.Mutex
	control net.Conn
	execs   int // The processes that the host had run beside the container's.
}

// requestStop has the guest send signal to the container's process. It
// reports false when there is no process to signal yet, or no longer.
func (s *guestServices) requestStop(signal string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.control == nil {
		return false
	}
	_, err := fmt.Fprintf(s.control, "STOP %s\n", signal)
	return err == nil
}

func (s *guestServices) close() {
	for _, done := range s.pending {
		<-done
	}
	for _, share := range s.shares {
		share.Close()
	}
	for _, lock := range s.volumes {
		lock.Close()
	}
	for _, lock := range s.fills {
		lock.Close()
	}
}

// start gives the guest's script a stream to the host as file descriptor fd,
// which serve has the host's end of. The guest opens it once, before the
// script runs.
func (s *guestServices) start(fd int, serve func(net.Conn) error) (<-chan error, error) {
	ln, err := s.sockets.Listen(0)
	if err != nil {
		return nil, err
	}
	s.streams = append(s.streams, fmt.Sprintf("%d=%d", fd, ln.Port()))
	done := make(chan error, 1)
	s.pending = append(s.pending, done)
	go func() {
		defer close(done)
		unhook := context.AfterFunc(s.ctx, func() { ln.Close() })
		c, err := ln.Accept()
		ln.Close()
		unhook()
		if err != nil {
			done <- err
			return
		}
		defer c.Close()
		unhook = context.AfterFunc(s.ctx, func() { c.Close() })
		defer unhook()
		done <- serve(c)
	}()
	return done, nil
}

// mountFiles gives the container files with content of their own. They come
// with the guest's first file system and stay in its memory, so that a secret
// is never written to a disk. mountVolumes puts the mounts in order.
func mountFiles(files []containerFile, init map[string][]byte, spec *specs.Spec, setup *strings.Builder) {
	for i, f := range files {
		name, source := fmt.Sprintf("timmy-file-%d", i), fmt.Sprintf("/run/timmy-files/%d", i)
		init[name] = []byte(f.content)
		uid, gid := int64(spec.Process.User.UID), int64(spec.Process.User.GID)
		if f.uid >= 0 {
			uid = f.uid
		}
		if f.gid >= 0 {
			gid = f.gid
		}
		fmt.Fprintf(setup, "install -D -m %04o -o %d -g %d /run/kw-lower/%s %s\n", f.mode, uid, gid, name, source)
		spec.Mounts = append(spec.Mounts, specs.Mount{Destination: f.target, Type: "bind", Source: source, Options: []string{"bind", "nosuid", "nodev", "ro"}})
	}
}

// mountVolumes gives the container its volumes. The guest fills an empty
// named volume with the files that the image has where it is mounted, before
// it mounts the volume, through a stream of its own from file descriptor 8
// on.
func (services *guestServices) mountVolumes(state string, volumes []volume, spec *specs.Spec, setup *strings.Builder) error {
	filled := map[string]bool{}
	for i, v := range volumes {
		source := v.source
		if v.named {
			// Keep it from being deleted while the container runs.
			lock, err := useVolume(services.ctx, filepath.Join(state, "volumes"), v.source)
			if err != nil {
				return err
			}
			services.volumes = append(services.volumes, lock)
			source = filepath.Join(state, "volumes", source)
		}
		if _, err := os.Stat(source); os.IsNotExist(err) {
			if err := os.MkdirAll(source, 0755); err != nil {
				return err
			}
		}
		s, err := share.Open(source, v.readonly)
		if err != nil {
			return err
		}
		services.shares = append(services.shares, s)
		if v.named && !v.nocopy && !filled[v.source] {
			filled[v.source] = true
			if err := services.fillVolume(state, v, s, setup); err != nil {
				return fmt.Errorf("fill volume %s: %w", v.source, err)
			}
		}
		tag, dir := fmt.Sprintf("volume%d", i), fmt.Sprintf("/run/timmy-volume-%d", i)
		services.mounts = append(services.mounts, roomette.Share{Tag: tag, FS: s.FS, Timeout: volumeTimeout})
		mode := "rw"
		if v.readonly {
			mode = "ro"
		}
		fmt.Fprintf(setup, "mkdir -p %s\nmount -t virtiofs -o %s %s %s\n", dir, mode, tag, dir)
		if s.FileMount() {
			dir += "/file"
		}
		spec.Mounts = append(spec.Mounts, specs.Mount{Destination: v.target, Type: "bind", Source: dir, Options: []string{"rbind", "nosuid", "nodev", mode}})
	}
	// A parent mount must be installed before a child mount.
	sort.SliceStable(spec.Mounts, func(i, j int) bool {
		return strings.Count(path.Clean(spec.Mounts[i].Destination), "/") < strings.Count(path.Clean(spec.Mounts[j].Destination), "/")
	})
	return nil
}

// fillVolume has the guest fill the named volume v, which s shares, if it
// is empty.
func (services *guestServices) fillVolume(state string, v volume, s *share.Share, setup *strings.Builder) error {
	dir := filepath.Join(state, "volumes")
	lock, err := claimVolumeFill(services.ctx, dir, v.source)
	if lock == nil {
		return err
	}
	services.fills = append(services.fills, lock)
	fd := 8 + len(services.fills) - 1
	_, err = services.start(fd, func(c net.Conn) error {
		defer lock.Close()
		if err := receiveVolumeFill(c, filepath.Join(dir, v.source), s.Own, s.Chmod); err != nil {
			err = fmt.Errorf("fill volume %s: %w", v.source, err)
			services.cancel(err)
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	if len(services.fills) == 1 {
		setup.WriteString(". /run/kw-lower/timmy-path\n")
		setup.WriteString(volumeFillScript)
	}
	fmt.Fprintf(setup, "fill_volume /data/container/rootfs %s %d\nexec %d>&-\n", shQuote(v.target), fd, fd)
	return nil
}

type sharedWriter struct {
	mu  sync.Mutex
	dst io.Writer
}

func (w *sharedWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.dst.Write(data)
}

// The guest waits for an acknowledgement before powering down, which it gets
// when the last bytes of both output streams have reached the host.
func (s *guestServices) attachOutput(stdout, stderr io.Writer) (<-chan error, error) {
	// As with os/exec, a caller can collect both streams in one bytes.Buffer.
	if reflect.ValueOf(stdout).Comparable() && stdout == stderr {
		stdout = &sharedWriter{dst: stdout}
		stderr = stdout
	}
	var outputDone []<-chan error
	for i, w := range []io.Writer{stdout, stderr} {
		done, err := s.start(3+i, func(c net.Conn) error { _, err := io.Copy(w, c); return err })
		if err != nil {
			return nil, err
		}
		outputDone = append(outputDone, done)
	}

	status, err := s.start(5, func(c net.Conn) error {
		// The guest says START once the container's process exists, unless
		// that has ended by then, and EXIT with its status in any case.
		var code int
		for lines := bufio.NewReader(c); ; {
			line, err := lines.ReadString('\n')
			if err != nil {
				return err
			}
			if line == "START\n" {
				s.mu.Lock()
				s.control = c
				s.mu.Unlock()
				if s.started != nil {
					s.started()
				}
				continue
			}
			if _, err := fmt.Sscanf(line, "EXIT %d\n", &code); err != nil {
				return fmt.Errorf("invalid guest status %q", line)
			}
			break
		}
		if code < 0 || code > 255 {
			return fmt.Errorf("invalid guest exit status %d", code)
		}
		for _, done := range outputDone {
			if err := <-done; err != nil {
				return err
			}
		}
		// A stop request must not follow the acknowledgement, which the
		// guest reads last.
		s.mu.Lock()
		s.control = nil
		_, err := io.WriteString(c, "OK\n")
		s.mu.Unlock()
		if err != nil {
			return err
		}
		if code != 0 {
			return ExitStatus(code)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return status, nil
}
