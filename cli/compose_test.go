package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/adrianliechti/roomette"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

// composeProject writes a Compose file and the files beside it into a new
// directory and makes that the current one.
func composeProject(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	// The directory names the project. Its name is random.
	t.Setenv("COMPOSE_PROJECT_NAME", "demo")
	return dir
}

const composeFile = `
services:
  web:
    image: registry.example.test/web:${TAG}
    hostname: front
    networks:
      default:
        aliases: [www]
    ports:
      - "8080:80"
      - "127.0.0.1:5353:53/udp"
      - "9000"
    expose: ["8000-8001", "53/udp"]
    environment:
      MODE: production
      FROM_HOST:
      UNSET:
    env_file: [service.env]
    entrypoint: ["/bin/server", "--verbose"]
    command: serve --port 80
    working_dir: /srv
    user: "1000:1000"
    stop_signal: SIGQUIT
    stop_grace_period: 3s
    depends_on:
      db:
        condition: service_started
    init: true
    read_only: true
    tmpfs:
      - /run
      - /var/cache:size=8m,exec
    volumes:
      - ./site:/srv/site:ro
      - data:/var/lib/data
      - /cache
      - type: tmpfs
        target: /tmp
        tmpfs:
          size: 1m
          mode: 0o1770
    extra_hosts:
      - "legacy=10.1.2.3"
      - "host.docker.internal=host-gateway"
    links: ["db:database"]
  db:
    image: registry.example.test/db
    platform: linux/amd64
    restart: on-failure:2
  worker:
    build:
      context: ./worker
      dockerfile: Dockerfile.worker
      target: release
      args:
        VERSION: "1.2"
        FROM_HOST:
    profiles: [jobs]
volumes:
  data:
`

func TestComposeProject(t *testing.T) {
	state, run := imageCLI(t)
	dir := composeProject(t, map[string]string{
		"compose.yaml": composeFile, ".env": "TAG=v2\n", "service.env": "FROM_FILE=file\nMODE=overridden\n",
		"worker/Dockerfile.worker": "FROM scratch\n",
		"local,dev.yaml":           "services:\n  proxy:\n    image: registry.example.test/proxy\n",
	})
	t.Setenv("FROM_HOST", "host")
	must := func(args ...string) string {
		t.Helper()
		out, _, err := run(append([]string{"compose"}, args...)...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return out
	}
	if got := must("config", "--services"); got != "db\nweb\n" {
		t.Fatalf("services: %q", got)
	}
	if got := must("-fcompose.yaml", "--file", "local,dev.yaml", "config", "--services"); got != "db\nproxy\nweb\n" {
		t.Fatalf("services with an override file: %q", got)
	}
	if got := must("--profile", "jobs", "config", "--images"); got != "registry.example.test/db:latest\nregistry.example.test/web:v2\ndemo-worker:latest\n" {
		t.Fatalf("images: %q", got)
	}
	if got := must("config", "worker", "--format", "json"); !json.Valid([]byte(got)) || !strings.Contains(got, `"target": "release"`) {
		t.Fatalf("config of a service in a profile: %q", got)
	}
	if got := must("config"); !strings.Contains(got, "registry.example.test/web:v2") || !strings.Contains(got, "name: demo\n") {
		t.Fatalf("config: %q", got)
	}
	for _, args := range [][]string{{"compose", "config", "missing"}, {"compose", "-f", "other.yaml", "config"}, {"compose", "config", "-f", "compose.yaml"}, {"compose", "run", "--pull", "sometimes"},
		{"compose", "run", "--build", "--no-build"}, {"compose", "run", "--exit-code-from", "worker"}, {"compose", "images", "--format", "yaml"}} {
		if _, _, err := run(args...); err == nil {
			t.Errorf("accepted %v", args)
		}
	}

	// Nothing is here yet. Only the web image is in the registry.
	if got := strings.Fields(must("images")); !slices.Equal(got, strings.Fields("SERVICE NAME TAG DIGEST db registry.example.test/db latest - web registry.example.test/web v2 -")) {
		t.Fatalf("images before the pull: %q", got)
	}
	web := testImage(t, "arm64")
	cmd := Command{Stdout: io.Discard, Stderr: io.Discard}
	if err := cmd.pushTags(t.Context(), web, mustDigest(t, web), []string{"registry.example.test/web:v2"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := run("compose", "pull"); err == nil {
		t.Fatal("pulled an image that the registry does not have")
	}
	out, stderr, err := run("compose", "--profile", "jobs", "pull", "--ignore-pull-failures")
	if err != nil || out != "" || !strings.Contains(stderr, "Service db:") || strings.Contains(stderr, "worker") {
		t.Fatalf("pull: %q, %q, %v", out, stderr, err)
	}
	if _, stderr, err := run("compose", "pull", "-q", "web"); err != nil || stderr != "" {
		t.Fatalf("quiet pull of one service: %q, %v", stderr, err)
	}
	if got := must("images", "-q"); got != "registry.example.test/web:v2\n" {
		t.Fatalf("image names: %q", got)
	}
	var listed []imageInfo
	if err := json.Unmarshal([]byte(must("images", "--format", "json", "web")), &listed); err != nil || len(listed) != 1 ||
		listed[0].Service != "web" || listed[0].Digest != mustDigest(t, web).String() || !slices.Equal(listed[0].Platforms, []string{"linux/arm64"}) {
		t.Fatalf("images as JSON: %+v, %v", listed, err)
	}

	project, err := composeSource{profiles: []string{"jobs"}}.load(t.Context(), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	image, platform, err := serviceImage(project, project.Services["web"])
	if err != nil {
		t.Fatal(err)
	}
	o, _, err := serviceOptions(project, project.Services["web"], image, platform)
	if err != nil {
		t.Fatal(err)
	}
	site := filepath.Join(dir, "site")
	if resolved, err := filepath.EvalSymlinks(dir); err == nil && o.volumes[0].source != site {
		site = filepath.Join(resolved, "site")
	}
	want := runOptions{
		image: "registry.example.test/web:v2", pull: "never", platform: hostPlatform(),
		workdir: "/srv", user: "1000:1000", hostname: "front", stopSignal: "SIGQUIT", init: true, readOnly: true,
		entrypoint: []string{"/bin/server", "--verbose"}, command: []string{"serve", "--port", "80"},
		env: []string{"FROM_FILE=file", "FROM_HOST=host", "MODE=production"},
		ports: []publishedPort{
			{"tcp", "0.0.0.0:8080", 80}, {"udp", "127.0.0.1:5353", 53}, {"tcp", "0.0.0.0:0", 9000},
		},
		volumes: []volume{
			{source: site, target: "/srv/site", readonly: true},
			{source: "demo_data", target: "/var/lib/data", named: true},
		},
		tmpfs: []tmpfsMount{
			{target: "/cache", options: []string{"exec", "tmpcopyup"}},
			{target: "/tmp", options: []string{"size=1048576", "mode=1770"}},
			{target: "/run"},
			{target: "/var/cache", options: []string{"size=8m", "exec"}},
		},
	}
	if fmt.Sprintf("%+v", o) != fmt.Sprintf("%+v", want) {
		t.Fatalf("options of a service:\n got %+v\nwant %+v", o, want)
	}
	if _, platform, err := serviceImage(project, project.Services["db"]); err != nil || platform.Architecture != "amd64" {
		t.Fatalf("platform of a service: %v, %v", platform, err)
	}
	for _, bad := range []string{"working_dir: relative", `ports: ["8000-8010:80"]`, "volumes: [\"./a:/\"]", "tmpfs: [relative]"} {
		composeProject(t, map[string]string{"compose.yaml": "services:\n  bad:\n    image: alpine\n    " + bad + "\n"})
		project, err := composeSource{}.load(t.Context(), nil, true)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := serviceOptions(project, project.Services["bad"], "alpine", platform); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	// A service that can be built is not pulled without an image, and with
	// --no-build its image has to be here.
	composeProject(t, map[string]string{"compose.yaml": "services:\n  app:\n    build: .\n"})
	if _, _, err := run("compose", "pull"); err != nil {
		t.Fatalf("pull of a service that is only built: %v", err)
	}
	if _, _, err := run("compose", "run", "--no-build"); !errors.Is(err, errNoImage) {
		t.Fatalf("run without the image: %v", err)
	}
	if entries, _ := os.ReadDir(state); len(entries) > 1 {
		t.Fatalf("a run that never started left files behind: %v", entries)
	}
}

// A config or a secret with content of its own is a file of the container,
// and one from a file of the host is mounted from there.
func TestServiceFiles(t *testing.T) {
	const file = `
services:
  app:
    image: app
    volumes:
      - ./data:/data
    configs:
      - inline
      - source: variable
        target: /etc/app/variable
        uid: "103"
        gid: "104"
        mode: 0440
      - source: file
        target: etc/app/file
        mode: 0400
    secrets:
      - token
      - source: key
        target: tls/key
        uid: "103"
configs:
  inline:
    content: |
      debug=${DEBUG}
      project=${COMPOSE_PROJECT_NAME}
      literal=$${DEBUG}
  variable:
    environment: SETTINGS
  file:
    file: ./app.conf
secrets:
  token:
    environment: TOKEN
  key:
    file: ./key.pem
`
	dir := composeProject(t, map[string]string{"compose.yaml": file, ".env": "DEBUG=on\n", "app.conf": "from a file\n", "key.pem": "private\n"})
	t.Setenv("SETTINGS", "from the environment")
	t.Setenv("TOKEN", "")
	project, err := composeSource{}.load(t.Context(), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	o, warnings, err := serviceOptions(project, project.Services["app"], "app", v1.Platform{})
	if err != nil {
		t.Fatal(err)
	}
	files := []containerFile{
		{target: "/inline", content: "debug=on\nproject=demo\nliteral=${DEBUG}\n", mode: 0444, uid: -1, gid: -1},
		{target: "/etc/app/variable", content: "from the environment", mode: 0440, uid: 103, gid: 104},
		// A variable that is set and empty makes an empty file.
		{target: "/run/secrets/token", mode: 0444, uid: -1, gid: -1},
	}
	if !slices.Equal(o.files, files) {
		t.Fatalf("files:\n got %+v\nwant %+v", o.files, files)
	}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil && o.volumes[0].source != filepath.Join(dir, "data") {
		dir = resolved
	}
	volumes := []volume{
		{source: filepath.Join(dir, "data"), target: "/data"},
		{source: filepath.Join(dir, "app.conf"), target: "/etc/app/file", readonly: true},
		{source: filepath.Join(dir, "key.pem"), target: "/run/secrets/tls/key", readonly: true},
	}
	if !slices.Equal(o.volumes, volumes) {
		t.Fatalf("volumes:\n got %+v\nwant %+v", o.volumes, volumes)
	}
	if len(warnings) != 2 || !strings.HasPrefix(warnings[0], "config file is mounted from its file") || !strings.HasPrefix(warnings[1], "secret key is mounted from its file") {
		t.Fatalf("warnings: %q", warnings)
	}
	// The guest gives each file its owner: the one that the service names,
	// or else the user of the container.
	spec := &specs.Spec{Process: &specs.Process{User: specs.User{UID: 1000, GID: 2000}}}
	init, setup := map[string][]byte{}, &strings.Builder{}
	mountFiles(o.files, init, spec, setup)
	if got := setup.String(); got != "install -D -m 0444 -o 1000 -g 2000 /run/kw-lower/timmy-file-0 /run/timmy-files/0\n"+
		"install -D -m 0440 -o 103 -g 104 /run/kw-lower/timmy-file-1 /run/timmy-files/1\n"+
		"install -D -m 0444 -o 1000 -g 2000 /run/kw-lower/timmy-file-2 /run/timmy-files/2\n" {
		t.Fatalf("setup: %q", got)
	}
	if string(init["timmy-file-1"]) != "from the environment" || len(init) != 3 || len(spec.Mounts) != 3 ||
		spec.Mounts[1].Destination != "/etc/app/variable" || spec.Mounts[1].Source != "/run/timmy-files/1" || !slices.Contains(spec.Mounts[1].Options, "ro") {
		t.Fatalf("mounts: %+v, files %q", spec.Mounts, init)
	}

	for _, tc := range []struct{ service, top, want string }{
		{"configs: [gone]", "configs:\n  gone:\n    file: ./gone.conf", "config gone: "},
		{"configs: [unset]", "configs:\n  unset:\n    environment: TIMMY_TEST_UNSET", "config unset: the variable TIMMY_TEST_UNSET is not set"},
		{"secrets: [unset]", "secrets:\n  unset:\n    environment: TIMMY_TEST_UNSET", "secret unset: the variable TIMMY_TEST_UNSET is not set"},
		{"configs: [outside]", "configs:\n  outside:\n    external: true", "config outside: it is external"},
		{"configs: [{source: a, uid: root}]", "configs:\n  a:\n    content: a", `config a: the owner "root" is not a number`},
		// Of two configs with one target, the loader keeps the last.
		{"configs: [{source: a, target: /run/secrets/b}]\n    secrets: [b]", "configs:\n  a:\n    content: a\nsecrets:\n  b:\n    environment: HOME", `secret b: invalid or repeated mount target "/run/secrets/b"`},
		{`volumes: ["./data:/run/secrets/a"]` + "\n    secrets: [a]", "secrets:\n  a:\n    environment: HOME", `secret a: invalid or repeated mount target "/run/secrets/a"`},
	} {
		composeProject(t, map[string]string{"compose.yaml": "services:\n  bad:\n    image: alpine\n    " + tc.service + "\n" + tc.top + "\n"})
		project, err := composeSource{}.load(t.Context(), nil, true)
		if err != nil {
			t.Fatalf("%s: %v", tc.service, err)
		}
		if _, _, err := serviceOptions(project, project.Services["bad"], "alpine", v1.Platform{}); err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %s", tc.service, err, tc.want)
		}
	}
}

// A service's guest has the CPUs and the memory of its limits. What else a
// Compose file says of its resources is ignored, with a warning.
func TestServiceResources(t *testing.T) {
	composeProject(t, map[string]string{"compose.yaml": `
services:
  limited:
    image: alpine
    cpus: 1.5
    mem_limit: 1g
  deployed:
    image: alpine
    deploy:
      replicas: 2
      resources:
        limits:
          cpus: "0.25"
          memory: 100M
          pids: 64
        reservations:
          memory: 64M
  both:
    image: alpine
    cpus: 3
    mem_limit: 512m
    deploy:
      resources:
        limits:
          cpus: "3"
          memory: 512m
  plain:
    image: alpine
    pids_limit: 100
    cpu_shares: 512
    mem_reservation: 1g
    shm_size: 64m
`})
	project, err := composeSource{}.load(t.Context(), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]struct {
		size    guestSize
		ignored string
	}{
		"limited":  {guestSize{cpus: 2, memory: 1 << 30}, ""},
		"deployed": {guestSize{cpus: 1, memory: 100 << 20}, "deploy.resources.limits.pids, deploy.resources.reservations"},
		"both":     {guestSize{cpus: 3, memory: 512 << 20}, ""},
		"plain":    {guestSize{}, "cpu_shares, mem_reservation, pids_limit"},
	} {
		s := project.Services[name]
		o, _, err := serviceOptions(project, s, "alpine", hostPlatform())
		if err != nil || o.size != want.size {
			t.Errorf("%s: %+v, %v", name, o.size, err)
		}
		if ignored := unsupported(unsupportedResources(s)); ignored != want.ignored {
			t.Errorf("%s ignores %q, want %q", name, ignored, want.ignored)
		}
	}
	if scale := project.Services["deployed"]; scale.GetScale() != 2 {
		t.Errorf("replicas: %d", scale.GetScale())
	}
	for _, bad := range []string{"cpus: 17", "mem_limit: 32m", "deploy: {resources: {limits: {memory: 200g}}}", "deploy: {resources: {limits: {cpus: '32'}}}"} {
		composeProject(t, map[string]string{"compose.yaml": "services:\n  bad:\n    image: alpine\n    " + bad + "\n"})
		project, err := composeSource{}.load(t.Context(), nil, true)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := serviceOptions(project, project.Services["bad"], "alpine", hostPlatform()); err == nil {
			t.Errorf("accepted %s", bad)
		} else if !strings.Contains(err.Error(), "a guest has") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}

func TestComposeInternalNetworks(t *testing.T) {
	composeProject(t, map[string]string{"compose.yaml": `
services:
  db:
    image: db
  client:
    image: client
    networks: [default]
  other:
    image: other
    networks: [separate]
  web:
    image: web
    networks: [outside]
  mixed:
    image: mixed
    networks: [outside, separate]
networks:
  default:
    internal: true
  separate:
    internal: true
  outside: {}
`})
	project, err := (composeSource{}).load(t.Context(), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	run := &serviceRun{services: map[string]*service{}}
	defer run.disconnect()
	for name, cfg := range project.Services {
		o, _, err := serviceOptions(project, cfg, cfg.Image, hostPlatform())
		if name == "mixed" {
			if err == nil || !strings.Contains(err.Error(), "internal network") {
				t.Fatalf("mixed networks: %v", err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		run.services[name] = &service{config: cfg, options: o}
	}
	if _, err := run.connect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(run.networks) != 3 {
		t.Fatalf("got %d networks", len(run.networks))
	}
	for name, s := range run.services {
		o := s.options
		if o.network == nil || (o.policy == roomette.NetworkIsolated) != (name != "web") {
			t.Errorf("network of %s: %+v", name, o)
		}
		peer := map[string]string{"db": "client", "client": "db"}[name]
		if peer == "" && len(o.hosts) != 1 || peer != "" && (len(o.hosts) != 2 || o.hosts[1] != run.services[peer].options.network.IP()+" "+peer) {
			t.Errorf("hosts of %s: %v", name, o.hosts)
		}
	}
}

func TestServiceNetwork(t *testing.T) {
	t.Setenv("TAG", "v1")
	composeProject(t, map[string]string{"service.env": "", "compose.yaml": strings.Replace(composeFile, "volumes:\n  data:", `  cache:
    image: cache
    depends_on: [db]
  replica:
    image: db
volumes:
  data:`, 1)})
	project, err := composeSource{}.load(t.Context(), nil, true)
	if err != nil {
		t.Fatal(err)
	}
	run := &serviceRun{services: map[string]*service{}}
	defer run.disconnect()
	for _, name := range []string{"web", "db", "replica", "cache"} {
		run.services[name] = &service{config: project.Services[name]}
	}
	// A port that the host publishes for a service.
	published, err := freeAddress("tcp", "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	run.services["db"].options.ports = []publishedPort{{"tcp", published, 5432}}
	warnings, err := run.connect(t.Context())
	if err != nil || len(warnings) != 0 {
		t.Fatalf("warnings: %q, %v", warnings, err)
	}
	// Every service has an address of its own on the project's network, in
	// the order of the names, after the address that the network began
	// with. The others find it there by its names, and it finds itself.
	addresses := map[string]string{"cache": "192.168.127.3", "db": "192.168.127.4", "replica": "192.168.127.5", "web": "192.168.127.6"}
	for name, want := range addresses {
		if got := run.services[name].options.network.IP(); got != want {
			t.Errorf("address of %s: %s, want %s", name, got, want)
		}
	}
	hosts := []string{
		"192.168.127.6 web front www", "192.168.127.3 cache", "192.168.127.4 db database", "192.168.127.5 replica",
		roomette.HostIP + " host.docker.internal", "10.1.2.3 legacy",
	}
	if got := run.services["web"].options.hosts; !slices.Equal(got, hosts) {
		t.Fatalf("hosts of web: %q", got)
	}
	if got := run.services["db"].options.hosts; !slices.Equal(got, []string{"192.168.127.4 db", "192.168.127.3 cache", "192.168.127.5 replica", "192.168.127.6 web front www"}) {
		t.Fatalf("hosts of db: %q", got)
	}
	// The host's proxy servers are not for the other services.
	direct := run.services["web"].options.direct
	if !slices.Equal(direct, []string{"cache", "db", "database", "replica"}) {
		t.Fatalf("names of web without a proxy: %q", direct)
	}
	for _, entry := range proxyEnv([]string{"http_proxy=http://proxy.example:3128", "no_proxy=internal.example"}, direct) {
		if name, list, _ := strings.Cut(entry, "="); strings.EqualFold(name, "no_proxy") &&
			(!strings.HasPrefix(list, "internal.example,localhost,") || !strings.HasSuffix(list, ",cache,db,database,replica")) {
			t.Errorf("%s: %s", name, list)
		}
	}
	if env := proxyEnv([]string{"http_proxy=http://proxy.example:3128", "no_proxy=*"}, direct); !slices.Contains(env, "no_proxy=*") {
		t.Errorf("a list of all names: %q", env)
	}
	// The published port is open from here on, and no service's localhost
	// is the host's.
	if c, err := net.DialTimeout("tcp", published, 5*time.Second); err != nil {
		t.Fatalf("the published port of a service: %v", err)
	} else {
		c.Close()
	}
	for name, s := range run.services {
		if s.options.loopback {
			t.Errorf("service %s shares the host's localhost", name)
		}
	}
	// A port that the host cannot give ends the run before it starts.
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	failing := &serviceRun{services: map[string]*service{"db": {config: project.Services["db"]}}}
	defer failing.disconnect()
	failing.services["db"].options.ports = []publishedPort{{"tcp", taken.Addr().String(), 5432}}
	if _, err := failing.connect(t.Context()); err == nil || !strings.HasPrefix(err.Error(), "service db: ") {
		t.Fatalf("publishing a port that is taken: %v", err)
	}

	// A service with the host's network is not on the project's: it shares
	// the host's localhost, and the others have no address for it.
	apart := &serviceRun{services: map[string]*service{}}
	defer apart.disconnect()
	for _, name := range []string{"web", "db"} {
		apart.services[name] = &service{config: project.Services[name]}
	}
	onHost := project.Services["db"]
	onHost.NetworkMode = "host"
	apart.services["db"].config = onHost
	project.Services["web"].ExtraHosts["broken"] = []string{"not-an-address"}
	apart.services["web"].config = project.Services["web"]
	warnings, err = apart.connect(t.Context())
	if err != nil || len(warnings) != 1 || !strings.Contains(warnings[0], "Service web: ignoring the extra host broken") {
		t.Fatalf("warnings: %q, %v", warnings, err)
	}
	if db := apart.services["db"].options; !db.loopback || db.network != nil || !slices.Equal(db.hosts, []string{roomette.GuestIP + " db"}) {
		t.Fatalf("a service with the host's network: %+v", db)
	}
	if got := apart.services["web"].options.hosts; !slices.Equal(got, []string{"192.168.127.3 web front www", roomette.HostIP + " host.docker.internal", "10.1.2.3 legacy"}) {
		t.Fatalf("hosts beside a service with the host's network: %q", got)
	}
}

// fakeServices runs services without a guest. Each runs until its script
// says or the run stops it.
type fakeServices struct {
	mu     sync.Mutex
	events []string
	script map[string]func(ctx context.Context, attempt int) error
	starts map[string]int
}

func (f *fakeServices) event(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, text)
}

func (f *fakeServices) start(ctx context.Context, s *service, o runOptions) error {
	name := s.config.Name
	f.mu.Lock()
	attempt := f.starts[name]
	f.starts[name]++
	f.mu.Unlock()
	script := f.script[name]
	if script == nil {
		// Run until stopped, like a server.
		script = func(ctx context.Context, _ int) error {
			<-ctx.Done()
			return ExitStatus(143)
		}
	}
	f.event("start " + name)
	if o.started != nil {
		o.started()
	}
	err := script(ctx, attempt)
	f.event(fmt.Sprint("end ", name, ": ", err))
	return err
}

func TestComposeRunOrder(t *testing.T) {
	const file = `
services:
  db:
    image: db
  migrate:
    image: migrate
    depends_on: [db]
  app:
    image: app
    restart: on-failure:2
    depends_on:
      migrate:
        condition: service_completed_successfully
      optional:
        condition: service_completed_successfully
        required: false
  optional:
    image: optional
`
	exit := func(code int) func(context.Context, int) error {
		return func(context.Context, int) error {
			if code == 0 {
				return nil
			}
			return ExitStatus(code)
		}
	}
	for _, tc := range []struct {
		name    string
		options composeRunOptions
		script  map[string]func(context.Context, int) error
		cancel  bool
		check   func(t *testing.T, err error, events []string, log string)
	}{
		{name: "in order", options: composeRunOptions{exitCodeFrom: "app"},
			script: map[string]func(context.Context, int) error{"migrate": exit(0), "app": exit(0), "optional": exit(1)},
			check: func(t *testing.T, err error, events []string, log string) {
				// Each service starts after what it depends on has started or
				// completed, and the one that counts stops the rest.
				order := strings.Join(events, ", ")
				at := func(event string) int { return slices.Index(events, event) }
				if err != nil || at("start db") < 0 || at("start db") > at("start migrate") || at("end migrate: <nil>") > at("start app") ||
					at("end optional: container exited with status 1") > at("start app") || strings.Count(order, "start app") != 1 ||
					!strings.HasSuffix(order, "end app: <nil>, end db: container exited with status 143") {
					t.Fatalf("%v: %s", err, order)
				}
				if !strings.Contains(log, "app exited with code 0\nStopping the other services\n") {
					t.Fatalf("log: %q", log)
				}
			}},
		{name: "restarts", options: composeRunOptions{exitCodeFrom: "app"},
			script: map[string]func(context.Context, int) error{"migrate": exit(0), "app": exit(7), "optional": exit(0)},
			check: func(t *testing.T, err error, events []string, log string) {
				var status ExitStatus
				if order := strings.Join(events, ", "); !errors.As(err, &status) || status != 7 || strings.Count(order, "start app") != 3 {
					t.Fatalf("%v: %s", err, order)
				}
				if strings.Count(log, "app restarting in") != 2 {
					t.Fatalf("log: %q", log)
				}
			}},
		{name: "failed dependency",
			script: map[string]func(context.Context, int) error{"migrate": exit(2), "optional": exit(0)},
			check: func(t *testing.T, err error, events []string, log string) {
				if order := strings.Join(events, ", "); err == nil || err.Error() != "service app: migrate, which it depends on, exited with status 2" ||
					strings.Contains(order, "start app") || !strings.Contains(order, "end db: container exited with status 143") {
					t.Fatalf("%v: %s", err, order)
				}
			}},
		{name: "does not start",
			script: map[string]func(context.Context, int) error{"db": func(context.Context, int) error { return errors.New("image has no command") }},
			check: func(t *testing.T, err error, events []string, log string) {
				if order := strings.Join(events, ", "); err == nil || err.Error() != "service db: image has no command" || strings.Contains(order, "start app") {
					t.Fatalf("%v: %s", err, order)
				}
			}},
		{name: "all exit", script: map[string]func(context.Context, int) error{"db": exit(1), "migrate": exit(0), "app": exit(0), "optional": exit(0)},
			check: func(t *testing.T, err error, events []string, log string) {
				if err != nil || len(events) != 8 {
					t.Fatalf("%v: %v", err, events)
				}
			}},
		{name: "abort", options: composeRunOptions{abort: true},
			script: map[string]func(context.Context, int) error{"migrate": exit(4), "optional": func(ctx context.Context, _ int) error {
				<-ctx.Done()
				return ExitStatus(9)
			}},
			check: func(t *testing.T, err error, events []string, log string) {
				var status ExitStatus
				if order := strings.Join(events, ", "); !errors.As(err, &status) || status != 4 || strings.Contains(order, "start app") {
					t.Fatalf("%v: %s", err, order)
				}
			}},
		{name: "interrupted", cancel: true, script: map[string]func(context.Context, int) error{"migrate": exit(0), "optional": exit(0)},
			check: func(t *testing.T, err error, events []string, log string) {
				if order := strings.Join(events, ", "); !errors.Is(err, context.Canceled) || strings.Count(order, "exited with status 143") != 2 ||
					!strings.Contains(log, "Stopping the services\n") {
					t.Fatalf("%v: %s, %q", err, order, log)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			composeProject(t, map[string]string{"compose.yaml": file})
			project, err := composeSource{}.load(t.Context(), nil, true)
			if err != nil {
				t.Fatal(err)
			}
			var log bytes.Buffer
			fake := &fakeServices{script: tc.script, starts: map[string]int{}}
			run := &serviceRun{options: tc.options, services: map[string]*service{}, start: fake.start}
			run.log = &serviceLog{stdout: &log, stderr: &log, prefix: true, width: 8}
			for i, name := range project.ServiceNames() {
				run.services[name] = &service{
					config: project.Services[name], started: make(chan struct{}), done: make(chan struct{}),
					out: Command{Stdout: run.log.writer(name, i, false), Stderr: run.log.writer(name, i, true)},
				}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancel {
				// Interrupt once the last service is up.
				go func() {
					for fake.count("start app") == 0 {
						time.Sleep(time.Millisecond)
					}
					cancel()
				}()
			}
			err = run.wait(ctx)
			tc.check(t, err, fake.events, log.String())
		})
	}
	for policy, want := range map[string][]bool{
		"": {false, false, false}, "no": {false, false, false}, "always": {true, true, true}, "unless-stopped": {true, true, true},
		"on-failure": {false, true, true}, "on-failure:1": {false, true, false},
	} {
		got := []bool{restartService(policy, 0, 0), restartService(policy, 1, 0), restartService(policy, 1, 1)}
		if !slices.Equal(got, want) {
			t.Errorf("restart %q: %v, want %v", policy, got, want)
		}
	}
}

func (f *fakeServices) count(event string) (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, e := range f.events {
		if e == event {
			n++
		}
	}
	return n
}

func TestServiceLog(t *testing.T) {
	var stdout, stderr bytes.Buffer
	log := &serviceLog{stdout: &stdout, stderr: &stderr, prefix: true, width: 6, color: true}
	web, db, problems := log.writer("web", 0, false), log.writer("worker", 11, false), log.writer("web", 0, true)
	fmt.Fprint(web, "one\ntw")
	fmt.Fprint(db, "partial")
	fmt.Fprint(web, "o\nthree")
	fmt.Fprint(db, " line\n")
	fmt.Fprint(problems, "failed\n")
	web.flush()
	db.flush()
	want := "\x1b[36mweb    |\x1b[0m one\n\x1b[36mweb    |\x1b[0m two\n\x1b[33mworker |\x1b[0m partial line\n\x1b[36mweb    |\x1b[0m three\n"
	if stdout.String() != want || stderr.String() != "\x1b[36mweb    |\x1b[0m failed\n" {
		t.Fatalf("log: %q, %q", &stdout, &stderr)
	}
	stdout.Reset()
	plain := (&serviceLog{stdout: &stdout, stderr: &stderr}).writer("web", 0, false)
	fmt.Fprint(plain, strings.Repeat("x", 70<<10))
	// A line is not held for ever, and is printed even without an end.
	fmt.Fprint(plain, "rest")
	plain.flush()
	if lines := strings.Split(stdout.String(), "\n"); len(lines) != 3 || len(lines[0]) != 70<<10 || lines[1] != "rest" {
		t.Fatalf("a long line: %d lines", len(lines))
	}
}

// Services in guests of their own, on the network of their project. One
// reaches two others by their names, over TCP and UDP, on ports that both
// of them use and that nothing declares, and the run ends with its status
// once the servers have stopped. Before that, one that is not root reads
// its configs and secrets.
func testGuestCompose(t *testing.T, tag string) {
	dir := composeProject(t, map[string]string{"key.pem": "from a file\n", "compose.yaml": `
services:
  server:
    image: ` + tag + `
    command: ["/probe", "serve", "8042", "8043", "stay"]
  other:
    image: ` + tag + `
    command: ["/probe", "serve", "8042", "8043", "stay"]
  files:
    image: ` + tag + `
    user: "1000:1000"
    command: ["/probe", "files", "/app.conf", "/etc/app/token", "/run/secrets/key", "/run/secrets/pem"]
    configs:
      - app.conf
      - source: token
        target: /etc/app/token
        uid: "7"
        gid: "1000"
        mode: 0440
    secrets: [key, pem]
  sized:
    image: ` + tag + `
    cpus: 3
    mem_limit: 512m
    command: ["/probe", "resources"]
  client:
    image: ` + tag + `
    depends_on:
      server:
        condition: service_started
      other:
        condition: service_started
      files:
        condition: service_completed_successfully
      sized:
        condition: service_completed_successfully
    command: ["/probe", "call", "server:8042", "other:8042", "udp/server:8043", "udp/other:8043"]
networks:
  default:
    internal: true
configs:
  app.conf:
    content: |
      name=${COMPOSE_PROJECT_NAME}
  token:
    environment: TIMMY_TEST_TOKEN
secrets:
  key:
    environment: TIMMY_TEST_KEY
  pem:
    file: ./key.pem
`})
	t.Setenv("TIMMY_TEST_TOKEN", "from a variable")
	t.Setenv("TIMMY_TEST_KEY", "it's $HOME")
	// Others can read the file on the host, and so in the container.
	if err := os.Chmod(filepath.Join(dir, "key.pem"), 0644); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	err := (Command{Stdout: &stdout, Stderr: &stderr}).Run(t.Context(), []string{"compose", "run", "--exit-code-from", "client", "--timeout", "5"})
	if err != nil || strings.Count(stdout.String(), "| listening\n") != 2 ||
		!strings.Contains(stdout.String(), "client | pong from server:8042\nclient | pong from other:8042\nclient | pong from udp/server:8043\nclient | pong from udp/other:8043\n") ||
		!strings.Contains(stderr.String(), "client exited with code 0\nStopping the other services\n") {
		t.Fatalf("%v: stdout %q, stderr %q", err, &stdout, &stderr)
	}
	// A file belongs to the user of the container unless the service names
	// another, and one from the host is as it is there: 0644, or on Windows,
	// whose chmod only clears the read-only attribute, 0666. The other
	// services print while files does, so its lines are taken from among
	// theirs.
	pem, err := os.Stat(filepath.Join(dir, "key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	want := `files  | /app.conf 0444 1000:1000 "name=demo\n"
files  | /etc/app/token 0440 7:1000 "from a variable"
files  | /run/secrets/key 0444 1000:1000 "it's $HOME"
` + fmt.Sprintf("files  | /run/secrets/pem %04o 0:0 \"from a file\\n\"\n", pem.Mode().Perm())
	var files strings.Builder
	for line := range strings.Lines(stdout.String()) {
		if strings.HasPrefix(line, "files  | ") {
			files.WriteString(line)
		}
	}
	if files.String() != want {
		t.Fatalf("configs and secrets: stdout %q, stderr %q", &stdout, &stderr)
	}
	// A service has the CPUs and the memory of its limits.
	_, sized, _ := strings.Cut(stdout.String(), "sized  | ")
	if cpus, kB, err := sizeOf(sized); err != nil || !hasSize(cpus, kB, guestSize{cpus: 3, memory: 512 << 20}) {
		t.Fatalf("resources of a service: stdout %q, stderr %q", &stdout, &stderr)
	}
}
