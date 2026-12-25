package cli

import (
	"cmp"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	gocli "github.com/adrianliechti/go-cli"
	"github.com/adrianliechti/roomette"
	"github.com/docker/cli/pkg/kvfile"
	"github.com/docker/go-units"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

type runOptions struct {
	interactive, tty    bool
	readOnly, init      bool
	privileged          bool
	capAdd, capDrop     []string
	image               string
	pull, workdir, user string
	entrypoint          []string // Replaces the image's entrypoint and command unless nil.
	platform            v1.Platform
	eitherPlatform      bool      // The image's other platform will do where it has none for platform, the host's.
	size                guestSize // The guest's CPUs and memory, where not the default.
	command             []string
	env                 []string
	ports               []publishedPort
	volumes             []volume
	tmpfs               []tmpfsMount
	hostname            string   // The default is "timmy".
	hosts               []string // Lines for the container's /etc/hosts.
	// The container's localhost is the host's, as with the host's network
	// in Docker: what either side listens on, the other reaches there.
	// Without it the container's localhost is its own.
	loopback bool
	policy   roomette.NetworkPolicy // Outbound access, also for a preconfigured network.

	// The rest is for a service of compose run. It has no flag of run.
	files   []containerFile // Its configs and secrets that are not files of the host.
	started func()          // Called when the container's process exists.
	// The service's part in the network of its project, where the other
	// services reach it and its ports are published already. Without one
	// the container has a network of its own.
	network         *roomette.Network
	internalNetwork string // Name of an internal Compose network, empty for the shared project network.
	// direct are the names that the host's proxy servers do not stand
	// before: the other services.
	direct []string
	// When the context ends, the container gets stopSignal, or the image's
	// own, and stopGrace to exit. With no grace the guest ends at once.
	stopSignal string
	stopGrace  time.Duration

	// The rest is for a container of the daemon, which outlives a run.
	daemon  *daemon          // Serves the API if the container mounts docker.sock.
	dir     string           // Keeps its root file system's delta, and so its files, from one run to the next.
	offline bool             // It has no network at all.
	input   io.Reader        // Its standard input, which a Close of its own ends.
	console specs.Box        // The first size of its terminal.
	resize  <-chan specs.Box // The sizes that its terminal takes after.
	// attach is called before the guest starts, with what reaches it, the
	// container's runtime spec and its image's accounts.
	attach func(services *guestServices, spec *specs.Spec, accounts imageAccounts)
}

type publishedPort struct {
	protocol, address string
	guest             uint16
}

// A containerFile is a file that the container can read but not change, with
// content that is given rather than found on the host.
type containerFile struct {
	target, content string
	mode            uint32
	uid, gid        int64 // The owner, or -1 for the one that the container runs as.
}
type volume struct {
	source, target  string
	named, readonly bool
	nocopy          bool // Leave an empty named volume empty, without the image's files.
}

// A tmpfsMount is a file system in the guest's memory, which ends with the
// container.
type tmpfsMount struct {
	target  string
	options []string // Those of mount(8), where exec, suid and dev undo the defaults.
}

// ExitStatus is the nonzero exit code reported by a container.
type ExitStatus int

// ExitCode returns the status to propagate from the parent CLI.
func (e ExitStatus) ExitCode() int { return int(e) }

func (e ExitStatus) Error() string { return fmt.Sprintf("container exited with status %d", int(e)) }

func (cmd Command) runCommand() *gocli.Command {
	return &gocli.Command{
		Name: "run", Category: "Containers", Usage: "Run a container", ArgsUsage: "IMAGE [ARGUMENTS...]",
		StopOnNthArg: new(1),
		Flags: append(platformOptions("Platform of the image, default the host's, "+hostPlatform().String()),
			gocli.StringFlag{Name: "cpus", Usage: "CPUs of the container's guest, up to 16 (default 1)"},
			gocli.StringFlag{Name: "memory", Usage: "Memory of the container's guest, such as 512m or 8g (default 2g)"},
			gocli.StringFlag{Name: "entrypoint", Usage: "Override the image entrypoint"},
			gocli.StringFlag{Name: "workdir", Aliases: []string{"w", "cwd"}, Usage: "Working directory inside the container"},
			gocli.StringFlag{Name: "user", Aliases: []string{"u"}, Usage: "Container user or UID, optionally followed by :GROUP or :GID"},
			gocli.StringFlag{Name: "pull", Value: "missing", Usage: "Pull policy (always, missing or never)"},
			gocli.StringSliceFlag{Name: "env", Aliases: []string{"e"}, NoSplit: true, Usage: "Set NAME=VALUE or inherit NAME from the host (repeatable)"},
			gocli.StringSliceFlag{Name: "env-file", NoSplit: true, Usage: "Read environment variables from a file (repeatable)"},
			gocli.StringSliceFlag{Name: "publish", Aliases: []string{"p"}, NoSplit: true, Usage: "Publish [HOST_IP:]HOST_PORT:CONTAINER_PORT[/tcp|udp] (repeatable)"},
			gocli.StringSliceFlag{Name: "volume", Aliases: []string{"v"}, NoSplit: true, Usage: "Mount HOST_PATH or VOLUME_NAME at /CONTAINER_PATH[:OPTIONS], with ro, rw or nocopy (repeatable)"},
			gocli.StringSliceFlag{Name: "mount", NoSplit: true, Usage: "Mount type=bind|volume|tmpfs,source=SOURCE,target=/CONTAINER_PATH[,readonly][,volume-nocopy] (repeatable)"},
			gocli.StringSliceFlag{Name: "tmpfs", NoSplit: true, Usage: "Mount a tmpfs at /CONTAINER_PATH[:OPTIONS], noexec unless OPTIONS say exec (repeatable)"},
			gocli.BoolFlag{Name: "read-only", Usage: "Mount the container's root file system read-only"},
			gocli.BoolFlag{Name: "privileged", Usage: "Grant full privileges inside this container's Linux guest"},
			gocli.Option[csvList]{Name: "cap-add", Usage: "Add a Linux capability in the guest, such as SYS_ADMIN, or ALL (repeatable)"},
			gocli.Option[csvList]{Name: "cap-drop", Usage: "Drop a Linux capability in the guest, or ALL (repeatable)"},
			gocli.StringFlag{Name: "hostname", Usage: "Host name of the container"},
			gocli.StringSliceFlag{Name: "add-host", NoSplit: true, Usage: "Add HOST:IP to /etc/hosts, with host-gateway for the host itself (repeatable)"},
			gocli.StringFlag{Name: "network", Aliases: []string{"net"}, Value: "host", Usage: "Network mode (host shares localhost, private has its own, public-only allows public IPs, isolated blocks outbound access)"},
			gocli.BoolFlag{Name: "init", Usage: "Run an init process that forwards signals and reaps processes"},
			gocli.BoolFlag{Name: "interactive", Aliases: []string{"i"}, Usage: "Attach standard input"},
			gocli.BoolFlag{Name: "tty", Aliases: []string{"t"}, Usage: "Allocate a pseudo-terminal"},
			gocli.BoolFlag{Name: "rm", Aliases: []string{"remove"}, Usage: "Remove the container on exit, which is always done"},
		),
		Action: func(ctx context.Context, f *gocli.Command) error {
			o, err := runOptionsFrom(f)
			if err != nil {
				return err
			}
			return cmd.runContainer(ctx, o)
		},
	}
}

func runOptionsFrom(f *gocli.Command) (runOptions, error) {
	o := runOptions{
		workdir: f.String("workdir"), user: f.String("user"), pull: f.String("pull"),
		readOnly: f.Bool("read-only"), privileged: f.Bool("privileged"),
		capAdd: f.StringSlice("cap-add"), capDrop: f.StringSlice("cap-drop"),
		hostname: f.String("hostname"), init: f.Bool("init"),
		interactive: f.Bool("interactive"), tty: f.Bool("tty"),
	}
	platform := platformFrom(f)
	network := f.String("network")
	if f.NArg() == 0 {
		return o, errors.New("run requires an image")
	}
	if _, err := guestCapabilities(o.privileged, o.capAdd, o.capDrop); err != nil {
		return o, err
	}
	if f.IsSet("entrypoint") {
		o.entrypoint = []string{}
		if entrypoint := f.String("entrypoint"); entrypoint != "" {
			o.entrypoint = []string{entrypoint}
		}
	}
	if o.workdir != "" && !path.IsAbs(o.workdir) {
		return o, errors.New("--workdir requires an absolute Linux path")
	}
	switch o.pull {
	case "always", "missing", "never":
	default:
		return o, fmt.Errorf("invalid --pull policy %q", o.pull)
	}
	var err error
	o.image, err = localReference(f.Args().First())
	if err != nil {
		return o, err
	}
	o.command = f.Args().Tail()
	o.env, err = parseRunEnv(f.StringSlice("env-file"), f.StringSlice("env"))
	if err != nil {
		return o, err
	}
	chosen, err := platform.get(hostPlatform().String())
	if err != nil {
		return o, err
	}
	o.platform, o.eitherPlatform = *chosen, !platform.chosen()
	if o.size, err = sizeFrom(f).get(); err != nil {
		return o, err
	}
	for _, s := range f.StringSlice("publish") {
		p, err := parsePort(s)
		if err != nil {
			return o, err
		}
		o.ports = append(o.ports, p)
	}
	switch network {
	case "host":
		o.loopback = true
	case "private":
	case "public-only":
		o.policy = roomette.NetworkPublicOnly
	case "isolated":
		o.policy = roomette.NetworkIsolated
	default:
		return o, fmt.Errorf("invalid --network %q, expected host, private, public-only or isolated", network)
	}
	if o.hostname != "" && (len(o.hostname) > 64 || !hostName.MatchString(o.hostname)) {
		return o, fmt.Errorf("invalid --hostname %q", o.hostname)
	}
	// As in Docker, the container finds its own name.
	o.hosts = []string{roomette.GuestIP + " " + cmp.Or(o.hostname, "timmy")}
	for _, s := range f.StringSlice("add-host") {
		line, err := parseAddHost(s)
		if err != nil {
			return o, err
		}
		o.hosts = append(o.hosts, line)
	}
	targets := map[string]bool{}
	target := func(t string) error {
		if targets[t] {
			return fmt.Errorf("duplicate mount target %s", t)
		}
		targets[t] = true
		return nil
	}
	for _, s := range f.StringSlice("volume") {
		v, err := parseVolume(s)
		if err == nil {
			err = target(v.target)
		}
		if err != nil {
			return o, err
		}
		o.volumes = append(o.volumes, v)
	}
	for _, s := range f.StringSlice("mount") {
		v, t, err := parseMount(s)
		if err != nil {
			return o, err
		}
		if t != nil {
			err = target(t.target)
			o.tmpfs = append(o.tmpfs, *t)
		} else {
			err = target(v.target)
			o.volumes = append(o.volumes, v)
		}
		if err != nil {
			return o, err
		}
	}
	for _, s := range f.StringSlice("tmpfs") {
		t, err := parseTmpfs("--tmpfs", s)
		if err == nil {
			err = target(t.target)
		}
		if err != nil {
			return o, err
		}
		o.tmpfs = append(o.tmpfs, t)
	}
	return o, nil
}

// hostName matches the names of --hostname and --add-host.
var hostName = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9_.-]*[a-zA-Z0-9])?$`)

// parseAddHost returns the line of /etc/hosts for HOST:IP or HOST=IP, where
// an IPv6 address may be in brackets. As in Docker and Compose, host-gateway
// is the host itself: what listens on the host's loopback.
func parseAddHost(s string) (string, error) {
	host, ip, ok := strings.Cut(s, "=")
	if !ok {
		host, ip, ok = strings.Cut(s, ":")
	}
	if ip == "host-gateway" {
		ip = roomette.HostIP
	}
	ip = strings.TrimSuffix(strings.TrimPrefix(ip, "["), "]")
	if !ok || !hostName.MatchString(host) || net.ParseIP(ip) == nil {
		return "", fmt.Errorf("invalid --add-host %q, expected HOST:IP", s)
	}
	return ip + " " + host, nil
}

// mountTarget is the clean form of an absolute path in the container other
// than its root.
func mountTarget(flag, target string) (string, error) {
	clean := path.Clean(target)
	if !path.IsAbs(target) || clean == "/" {
		return "", fmt.Errorf("invalid %s target %q, expected an absolute path other than /", flag, target)
	}
	return clean, nil
}

// parseTmpfs reads /CONTAINER_PATH[:OPTIONS] of --tmpfs or of the tmpfs of a
// service, where the options are those of mount(8) for tmpfs, such as
// size=64m or mode=1777.
func parseTmpfs(what, s string) (tmpfsMount, error) {
	target, options, _ := strings.Cut(s, ":")
	var t tmpfsMount
	var err error
	if t.target, err = mountTarget(what, target); err != nil {
		return t, err
	}
	if options != "" {
		t.options = strings.Split(options, ",")
	}
	if slices.Contains(t.options, "") {
		return t, fmt.Errorf("invalid %s %q, expected /CONTAINER_PATH[:OPTION,...]", what, s)
	}
	return t, nil
}

// parseMount reads a --mount: a host path as type=bind, a named volume as
// type=volume and a tmpfs as type=tmpfs, with the keys that Docker and
// Apple's container give them.
func parseMount(s string) (volume, *tmpfsMount, error) {
	var v volume
	var t tmpfsMount
	fields, err := csv.NewReader(strings.NewReader(s)).Read()
	if err != nil {
		return v, nil, fmt.Errorf("invalid --mount %q: %w", s, err)
	}
	kind, target := "volume", ""
	for _, field := range fields {
		key, value, hasValue := strings.Cut(field, "=")
		switch key {
		case "type":
			kind = value
		case "source", "src":
			v.source = value
		case "target", "destination", "dst":
			target = value
		case "readonly", "ro", "volume-nocopy":
			set := true
			if hasValue {
				if set, err = strconv.ParseBool(value); err != nil {
					return v, nil, fmt.Errorf("invalid --mount %q: %s is not true or false", s, key)
				}
			}
			if key == "volume-nocopy" {
				v.nocopy = set
			} else {
				v.readonly = set
			}
		case "tmpfs-size":
			size, err := units.RAMInBytes(value)
			if err != nil || size <= 0 {
				return v, nil, fmt.Errorf("invalid --mount %q: tmpfs-size %q", s, value)
			}
			t.options = append(t.options, "size="+strconv.FormatInt(size, 10))
		case "tmpfs-mode":
			mode, err := strconv.ParseUint(value, 8, 32)
			if err != nil || mode > 07777 {
				return v, nil, fmt.Errorf("invalid --mount %q: tmpfs-mode %q is not an octal mode", s, value)
			}
			t.options = append(t.options, fmt.Sprintf("mode=%o", mode))
		default:
			return v, nil, fmt.Errorf("unsupported --mount option %q", key)
		}
	}
	if target == "" {
		return v, nil, fmt.Errorf("invalid --mount %q: it needs a target", s)
	}
	if kind != "tmpfs" && len(t.options) > 0 {
		return v, nil, fmt.Errorf("invalid --mount %q: tmpfs options for a %s mount", s, kind)
	}
	if kind != "volume" && v.nocopy {
		return v, nil, fmt.Errorf("invalid --mount %q: volume-nocopy for a %s mount", s, kind)
	}
	switch kind {
	case "tmpfs":
		if v.source != "" {
			return v, nil, fmt.Errorf("invalid --mount %q: a tmpfs has no source", s)
		}
		if t.target, err = mountTarget("--mount", target); err != nil {
			return v, nil, err
		}
		if v.readonly {
			t.options = append(t.options, "ro")
		}
		return v, &t, nil
	case "bind":
		if v.source == "" {
			return v, nil, fmt.Errorf("invalid --mount %q: a bind mount needs a source", s)
		}
		// Unlike --volume, which creates it, as Docker does.
		if !dockerSocketSource(v.source) {
			if _, err := os.Stat(v.source); err != nil {
				return v, nil, fmt.Errorf("bind source: %w", err)
			}
		}
	case "volume":
		if !volumeName.MatchString(v.source) || !filepath.IsLocal(v.source) {
			return v, nil, fmt.Errorf("invalid --mount %q: a volume needs a name as its source", s)
		}
		v.named = true
	default:
		return v, nil, fmt.Errorf("invalid --mount %q: type is bind, volume or tmpfs", s)
	}
	v.target, err = mountTarget("--mount", target)
	return v, nil, err
}

func parseRunEnv(files, flags []string) ([]string, error) {
	var env []string
	for _, file := range files {
		entries, err := kvfile.Parse(file, os.LookupEnv)
		if err != nil {
			return nil, err
		}
		env = append(env, entries...)
	}
	for _, entry := range flags {
		key, _, assigned := strings.Cut(entry, "=")
		if key == "" {
			return nil, errors.New("--env requires a variable name")
		}
		if !assigned {
			if value, ok := os.LookupEnv(key); ok {
				entry = key + "=" + value
			}
		}
		env = append(env, entry)
	}
	for _, entry := range env {
		if strings.IndexByte(entry, 0) >= 0 {
			return nil, errors.New("environment variable contains a NUL byte")
		}
	}
	return env, nil
}

func parsePort(s string) (publishedPort, error) {
	var p publishedPort
	addr, proto, ok := strings.Cut(s, "/")
	if !ok {
		proto = "tcp"
	}
	host, guest, ok := strings.Cut(addr, ":")
	ip := "0.0.0.0"
	if i := strings.LastIndexByte(addr, ':'); ok && i != len(host) {
		guest = addr[i+1:]
		var err error
		ip, host, err = net.SplitHostPort(addr[:i])
		if err != nil || net.ParseIP(ip) == nil {
			return p, fmt.Errorf("invalid host IP in --publish %q", s)
		}
	}
	h, err1 := strconv.ParseUint(host, 10, 16)
	g, err2 := strconv.ParseUint(guest, 10, 16)
	if !ok || h == 0 || g == 0 || err1 != nil || err2 != nil || (proto != "tcp" && proto != "udp") {
		return p, fmt.Errorf("invalid --publish %q, expected [IP:]HOST_PORT:CONTAINER_PORT[/tcp|udp]", s)
	}
	return publishedPort{proto, net.JoinHostPort(ip, strconv.FormatUint(h, 10)), uint16(g)}, nil
}

var volumeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

func parseVolume(s string) (volume, error) {
	var v volume
	spec := s
	// The options follow the last colon. A target has a slash.
	if i := strings.LastIndexByte(spec, ':'); i > 0 && !strings.Contains(spec[i+1:], "/") {
		for option := range strings.SplitSeq(spec[i+1:], ",") {
			switch option {
			case "ro", "rw":
				v.readonly = option == "ro"
			case "nocopy":
				v.nocopy = true
			default:
				return v, fmt.Errorf("invalid --volume %q, unknown option %q", s, option)
			}
		}
		spec = spec[:i]
	}
	i := strings.LastIndexByte(spec, ':')
	if i <= 0 || !path.IsAbs(spec[i+1:]) {
		return v, fmt.Errorf("invalid --volume %q, expected SOURCE:/DEST[:ro|rw|nocopy]", s)
	}
	v.source, v.target = spec[:i], path.Clean(spec[i+1:])
	if v.target == "/" {
		return v, errors.New("cannot mount a volume over the container root")
	}
	v.named = volumeName.MatchString(v.source) && filepath.IsLocal(v.source)
	if !v.named && !dockerSocketSource(v.source) && !filepath.IsAbs(v.source) && v.source != "." && v.source != ".." && !strings.HasPrefix(v.source, "."+string(os.PathSeparator)) && !strings.HasPrefix(v.source, ".."+string(os.PathSeparator)) && !strings.HasPrefix(v.source, "./") && !strings.HasPrefix(v.source, "../") {
		return v, fmt.Errorf("invalid volume source %q, use a name or a host path", v.source)
	}
	return v, nil
}
