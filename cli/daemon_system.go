package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/docker/cli/cli/config/types"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/registry"
	"github.com/moby/moby/api/types/system"
)

// routes are the endpoints of the API, without the version that a path
// starts with.
func (d *daemon) routes() *http.ServeMux {
	mux := http.NewServeMux()
	h := func(pattern string, f func(http.ResponseWriter, *http.Request) error) { mux.Handle(pattern, handle(f)) }
	unsupported := func(pattern, what string) {
		h(pattern, func(w http.ResponseWriter, r *http.Request) error { return notImplemented(what) })
	}

	h("GET /_ping", d.ping)
	h("GET /version", d.versionRequest)
	h("GET /info", d.infoRequest)
	h("POST /auth", d.authRequest)
	h("GET /events", d.getEvents)
	h("GET /system/df", d.diskUsage)

	h("POST /containers/create", d.createContainer)
	h("GET /containers/json", d.listContainers)
	h("POST /containers/prune", d.pruneContainers)
	h("GET /containers/{id}/json", d.inspectContainer)
	h("POST /containers/{id}/start", d.startContainer)
	h("POST /containers/{id}/stop", d.stopContainer)
	h("POST /containers/{id}/restart", d.restartContainer)
	h("POST /containers/{id}/kill", d.killContainer)
	h("POST /containers/{id}/wait", d.waitContainer)
	h("POST /containers/{id}/attach", d.attachContainer)
	h("GET /containers/{id}/logs", d.containerLogs)
	h("POST /containers/{id}/resize", d.resizeContainer)
	h("POST /containers/{id}/rename", d.renameContainer)
	h("POST /containers/{id}/update", d.updateContainer)
	h("DELETE /containers/{id}", d.removeContainerRequest)
	h("GET /containers/{id}/top", d.topContainer)
	h("GET /containers/{id}/stats", d.containerStats)
	h("POST /containers/{id}/exec", d.createExec)
	h("GET /containers/{id}/archive", d.getArchive)
	h("HEAD /containers/{id}/archive", d.statArchive)
	h("PUT /containers/{id}/archive", d.putArchive)
	unsupported("POST /containers/{id}/pause", "pausing a container")
	unsupported("POST /containers/{id}/unpause", "pausing a container")
	unsupported("GET /containers/{id}/export", "exporting a container")
	unsupported("GET /containers/{id}/changes", "listing the changes of a container")
	unsupported("POST /commit", "committing a container")

	h("POST /exec/{id}/start", d.startExec)
	h("POST /exec/{id}/resize", d.resizeExec)
	h("GET /exec/{id}/json", d.inspectExec)

	h("POST /images/create", d.pullRequest)
	h("GET /images/json", d.listImagesRequest)
	h("POST /images/load", d.loadRequest)
	h("POST /images/prune", d.pruneImages)
	h("GET /images/get", func(w http.ResponseWriter, r *http.Request) error { return d.saveRequest(w, r, r.URL.Query()["names"]) })
	unsupported("GET /images/search", "searching a registry")
	h("GET /images/{rest...}", d.imageRequest)
	h("POST /images/{rest...}", d.imageRequest)
	h("DELETE /images/{rest...}", d.imageRequest)
	h("GET /distribution/{rest...}", d.distributionInspect)

	h("GET /volumes", d.listVolumesRequest)
	h("POST /volumes/create", d.createVolumeRequest)
	h("POST /volumes/prune", d.pruneVolumes)
	h("GET /volumes/{name}", d.inspectVolumeRequest)
	h("DELETE /volumes/{name}", d.removeVolumeRequest)

	h("GET /networks", d.listNetworks)
	h("POST /networks/create", d.createNetwork)
	h("POST /networks/prune", d.pruneNetworks)
	h("GET /networks/{id}", d.inspectNetwork)
	h("DELETE /networks/{id}", d.removeNetwork)
	h("POST /networks/{id}/connect", d.connectNetwork)
	h("POST /networks/{id}/disconnect", d.disconnectNetwork)

	h("POST /build", d.legacyBuild)
	h("POST /build/prune", d.pruneBuildCache)
	h("POST /build/cancel", func(w http.ResponseWriter, r *http.Request) error { w.WriteHeader(http.StatusOK); return nil })
	h("POST /session", d.buildSession)
	h("POST /grpc", d.buildGRPC)

	h("GET /plugins", func(w http.ResponseWriter, r *http.Request) error { writeJSON(w, http.StatusOK, []any{}); return nil })
	unsupported("GET /swarm", "swarm mode")
	unsupported("POST /swarm/init", "swarm mode")
	unsupported("GET /services", "swarm mode")
	unsupported("GET /nodes", "swarm mode")
	unsupported("GET /secrets", "swarm mode")
	unsupported("GET /configs", "swarm mode")
	mux.Handle("/", handle(func(w http.ResponseWriter, r *http.Request) error {
		return notFound("page not found")
	}))
	return mux
}

func (d *daemon) ping(w http.ResponseWriter, r *http.Request) error {
	h := w.Header()
	h.Set("API-Version", apiVersion)
	h.Set("Builder-Version", "2")
	h.Set("Docker-Experimental", "false")
	h.Set("OSType", "linux")
	h.Set("Swarm", "inactive")
	h.Set("Cache-Control", "no-cache, no-store, must-revalidate")
	h.Set("Pragma", "no-cache")
	h.Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		io.WriteString(w, "OK")
	}
	return nil
}

// dockerArch is the name that Docker gives the host's processor.
func dockerArch() string {
	if runtime.GOARCH == "amd64" {
		return "x86_64"
	}
	return "aarch64"
}

func (d *daemon) versionRequest(w http.ResponseWriter, r *http.Request) error {
	v := system.VersionResponse{
		Platform: system.PlatformInfo{Name: "timmy"}, Version: d.version, APIVersion: apiVersion, MinAPIVersion: apiMinVersion,
		Os: "linux", Arch: runtime.GOARCH, KernelVersion: "roomette", GoVersion: runtime.Version(), GitCommit: "timmy",
		Components: []system.ComponentVersion{{Name: "Engine", Version: d.version, Details: map[string]string{
			"ApiVersion": apiVersion, "MinAPIVersion": apiMinVersion, "Os": "linux", "Arch": runtime.GOARCH, "GoVersion": runtime.Version(),
			"KernelVersion": "roomette", "GitCommit": "timmy", "Experimental": "false", "HostOs": runtime.GOOS,
		}}},
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

func (d *daemon) infoRequest(w http.ResponseWriter, r *http.Request) error {
	info := system.Info{
		ID: d.daemonID(), Name: hostname(), ServerVersion: d.version, OperatingSystem: "timmy (each container a Roomette guest)",
		OSType: "linux", Architecture: dockerArch(), NCPU: runtime.NumCPU(), MemTotal: hostMemory(), DockerRootDir: d.state,
		Driver: "timmy", DriverStatus: [][2]string{{"driver-type", "io.containerd.snapshotter.v1"}},
		KernelVersion: "roomette", LoggingDriver: "json-file", CgroupDriver: "none", CgroupVersion: "2",
		DefaultRuntime: "crun", IndexServerAddress: "https://index.docker.io/v1/", SystemTime: time.Now().Format(time.RFC3339Nano),
		HTTPProxy: os.Getenv("HTTP_PROXY"), HTTPSProxy: os.Getenv("HTTPS_PROXY"), NoProxy: os.Getenv("NO_PROXY"),
		Labels: []string{}, SecurityOptions: []string{}, Warnings: []string{},
		Runtimes:       map[string]system.RuntimeWithStatus{"crun": {Runtime: system.Runtime{Path: "crun"}}},
		RegistryConfig: &registry.ServiceConfig{IndexConfigs: map[string]*registry.IndexInfo{}},
	}
	info.Plugins.Volume = []string{"local"}
	info.Plugins.Network = []string{"bridge", "host", "null"}
	info.Plugins.Log = []string{"json-file"}
	info.Swarm.LocalNodeState = "inactive"
	images, err := listImages(d.imagesDir())
	if err == nil {
		seen := map[string]bool{}
		for _, i := range images {
			seen[i.Digest] = true
		}
		info.Images = len(seen)
	}
	for _, c := range d.containerList() {
		c.mu.Lock()
		switch c.rec.State.Status {
		case container.StateRunning, container.StateRestarting:
			info.ContainersRunning++
		default:
			info.ContainersStopped++
		}
		c.mu.Unlock()
		info.Containers++
	}
	writeJSON(w, http.StatusOK, info)
	return nil
}

// daemonID is the ID of the daemon's state directory, made once.
func (d *daemon) daemonID() string {
	path := d.state + "/daemon-id"
	if data, err := os.ReadFile(path); err == nil {
		return strings.TrimSpace(string(data))
	}
	id := randomID()[:32]
	os.WriteFile(path, []byte(id+"\n"), 0600)
	return id
}

func hostname() string {
	name, _ := os.Hostname()
	return name
}

// hostMemory is the host's memory, where it can be read.
func hostMemory() int64 {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(data), "\n") {
		if rest, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			var kb int64
			for _, c := range strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "kB")) {
				if c >= '0' && c <= '9' {
					kb = kb*10 + int64(c-'0')
				}
			}
			return kb << 10
		}
	}
	return 0
}

// authRequest checks the credentials of a registry, as docker login does
// before it saves them.
func (d *daemon) authRequest(w http.ResponseWriter, r *http.Request) error {
	var auth registry.AuthConfig
	if err := readJSON(r, &auth); err != nil {
		return err
	}
	reg, err := loginRegistry(auth.ServerAddress)
	if err != nil {
		return badRequest("%v", err)
	}
	entry := types.AuthConfig{Username: auth.Username, Password: auth.Password, IdentityToken: auth.IdentityToken, RegistryToken: auth.RegistryToken, ServerAddress: auth.ServerAddress}
	if err := verifyLogin(r.Context(), reg, entry); err != nil {
		return apiError{http.StatusUnauthorized, err}
	}
	writeJSON(w, http.StatusOK, registry.AuthResponse{Status: "Login Succeeded"})
	return nil
}

// diskUsage says what the images, the containers and the volumes take.
func (d *daemon) diskUsage(w http.ResponseWriter, r *http.Request) error {
	type usage struct {
		LayersSize int64
		Images     []any
		Containers []any
		Volumes    []any
		BuildCache []any
	}
	u := usage{Images: []any{}, Containers: []any{}, Volumes: []any{}, BuildCache: []any{}}
	if images, err := listImages(d.imagesDir()); err == nil {
		for _, i := range images {
			u.LayersSize += i.Size
		}
	}
	return json.NewEncoder(w).Encode(u)
}

// updateContainer takes the changes of docker update that apply to the next
// run: its restart policy, and its CPUs and memory.
func (d *daemon) updateContainer(w http.ResponseWriter, r *http.Request) error {
	c, err := d.findContainer(r.PathValue("id"))
	if err != nil {
		return err
	}
	var req container.UpdateConfig
	if err := readJSON(r, &req); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	host := c.rec.HostConfig
	if req.RestartPolicy.Name != "" {
		host.RestartPolicy = req.RestartPolicy
	}
	if req.NanoCPUs != 0 {
		host.NanoCPUs = req.NanoCPUs
	}
	if req.Memory != 0 {
		host.Memory = req.Memory
	}
	if _, err := hostConfigSize(host); err != nil {
		return badRequest("%v", err)
	}
	c.saveLocked()
	warnings := []string{}
	if c.run != nil && (req.NanoCPUs != 0 || req.Memory != 0) {
		warnings = append(warnings, "the CPUs and the memory of a guest change with its next start")
	}
	writeJSON(w, http.StatusOK, container.UpdateResponse{Warnings: warnings})
	return nil
}
