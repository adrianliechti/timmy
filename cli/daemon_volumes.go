package cli

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/moby/moby/api/types/events"
	dockervolume "github.com/moby/moby/api/types/volume"
)

// The volumes of the daemon are those of timmy run and compose: directories
// below volumes in the state directory, which the guests share. What Docker
// keeps of a volume besides its files, its labels and its options, is in
// volumes/.labels, which no volume's name can be.

func (d *daemon) volumesDir() string { return filepath.Join(d.state, "volumes") }

// volumeMeta is what a volume has besides its files.
type volumeMeta struct {
	Created time.Time
	Labels  map[string]string `json:",omitempty"`
	Options map[string]string `json:",omitempty"`
}

func (d *daemon) volumeMeta(name string) volumeMeta {
	var m volumeMeta
	data, err := os.ReadFile(filepath.Join(d.volumesDir(), ".labels", name+".json"))
	if err == nil {
		json.Unmarshal(data, &m)
	}
	if m.Created.IsZero() {
		if info, err := os.Stat(filepath.Join(d.volumesDir(), name)); err == nil {
			m.Created = info.ModTime()
		}
	}
	return m
}

func (d *daemon) volume(name string, size bool) (dockervolume.Volume, error) {
	info, err := describeVolume(d.volumesDir(), name)
	if errors.Is(err, errNoVolume) {
		return dockervolume.Volume{}, notFound("get %s: no such volume", name)
	}
	if err != nil {
		return dockervolume.Volume{}, err
	}
	m := d.volumeMeta(name)
	v := dockervolume.Volume{
		Name: name, Driver: "local", Mountpoint: info.Source, Scope: "local",
		CreatedAt: m.Created.Format(time.RFC3339), Labels: cloneMap(m.Labels), Options: cloneMap(m.Options),
	}
	if size {
		v.UsageData = &dockervolume.UsageData{Size: info.Size, RefCount: int64(len(d.volumeUsers(name)))}
	}
	return v, nil
}

// volumeUsers are the containers that mount a volume, whether they run or
// not.
func (d *daemon) volumeUsers(name string) []string {
	var users []string
	for _, c := range d.containerList() {
		c.mu.Lock()
		volumes, _, _ := containerMounts(c.rec.HostConfig, d.volumesDir())
		for _, v := range volumes {
			if v.named && v.source == name {
				users = append(users, c.rec.ID)
				break
			}
		}
		c.mu.Unlock()
	}
	return users
}

func (d *daemon) createVolumeRequest(w http.ResponseWriter, r *http.Request) error {
	var req dockervolume.CreateRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if req.Driver != "" && req.Driver != "local" {
		return badRequest("timmy has local volumes only, not %s", req.Driver)
	}
	for option := range req.DriverOpts {
		return badRequest("timmy's volumes are directories, without options such as %s", option)
	}
	if req.Name == "" {
		req.Name = randomID()
	}
	if !volumeName.MatchString(req.Name) {
		return badRequest("create %s: %q includes invalid characters for a local volume name, only \"[a-zA-Z0-9][a-zA-Z0-9_.-]\" are allowed", req.Name, req.Name)
	}
	dir := d.volumesDir()
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	// Creating a volume that is there already is no error, as in Docker.
	err := os.Mkdir(filepath.Join(dir, req.Name), 0755)
	if err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	if err == nil {
		meta := volumeMeta{Created: time.Now(), Labels: req.Labels}
		if err := os.MkdirAll(filepath.Join(dir, ".labels"), 0755); err != nil {
			return err
		}
		if err := writeAtomic(filepath.Join(dir, ".labels", req.Name+".json"), func(w io.Writer) error { return json.NewEncoder(w).Encode(meta) }); err != nil {
			return err
		}
		d.events.publish(events.VolumeEventType, events.ActionCreate, req.Name, map[string]string{"driver": "local"})
	}
	v, err := d.volume(req.Name, false)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, v)
	return nil
}

func (d *daemon) listVolumesRequest(w http.ResponseWriter, r *http.Request) error {
	f, err := parseFilters(r)
	if err != nil {
		return err
	}
	names, err := volumeNames(d.volumesDir())
	if err != nil {
		return err
	}
	list := dockervolume.ListResponse{Volumes: []dockervolume.Volume{}, Warnings: []string{}}
	for _, name := range names {
		v, err := d.volume(name, false)
		if err != nil {
			continue
		}
		dangling := len(d.volumeUsers(name)) == 0
		if !f.match("name", func(s string) bool { return strings.Contains(name, s) }) ||
			!f.match("driver", func(s string) bool { return s == "local" }) ||
			!f.match("dangling", func(s string) bool { return (s == "true" || s == "1") == dangling }) ||
			!f.labels(v.Labels) {
			continue
		}
		list.Volumes = append(list.Volumes, v)
	}
	writeJSON(w, http.StatusOK, list)
	return nil
}

func (d *daemon) inspectVolumeRequest(w http.ResponseWriter, r *http.Request) error {
	v, err := d.volume(r.PathValue("name"), false)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

func (d *daemon) removeVolumeRequest(w http.ResponseWriter, r *http.Request) error {
	name := r.PathValue("name")
	if _, err := d.deleteVolume(name); err != nil {
		var e apiError
		if errors.As(err, &e) && e.status == http.StatusNotFound && boolParam(r, "force") {
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// deleteVolume deletes a volume that no container mounts, and returns the
// size of its files.
func (d *daemon) deleteVolume(name string) (int64, error) {
	dir := d.volumesDir()
	if _, err := d.volume(name, false); err != nil {
		return 0, err
	}
	if users := d.volumeUsers(name); len(users) > 0 {
		return 0, conflict("remove %s: volume is in use - [%s]", name, strings.Join(users, ", "))
	}
	lock, err := lockVolume(dir, name)
	if err != nil {
		return 0, err
	}
	defer lock.Close()
	locked, err := lock.TryLock()
	if err != nil {
		return 0, err
	}
	if !locked {
		return 0, conflict("remove %s: volume is in use by a container of timmy run or compose", name)
	}
	size, err := removeVolume(dir, name)
	if err != nil {
		return 0, err
	}
	os.Remove(filepath.Join(dir, ".labels", name+".json"))
	d.events.publish(events.VolumeEventType, events.ActionDestroy, name, map[string]string{"driver": "local"})
	return size, nil
}

// pruneVolumes deletes the volumes that no container mounts. Like Docker,
// it takes the named ones only when told all: the others would be anonymous,
// which timmy keeps on a container's own disk.
func (d *daemon) pruneVolumes(w http.ResponseWriter, r *http.Request) error {
	f, err := parseFilters(r)
	if err != nil {
		return err
	}
	report := dockervolume.PruneReport{VolumesDeleted: []string{}}
	all := f.match("all", func(v string) bool { return v == "true" || v == "1" }) && len(f["all"]) > 0
	if all {
		names, err := volumeNames(d.volumesDir())
		if err != nil {
			return err
		}
		for _, name := range names {
			if !f.labels(d.volumeMeta(name).Labels) {
				continue
			}
			if size, err := d.deleteVolume(name); err == nil {
				report.VolumesDeleted = append(report.VolumesDeleted, name)
				report.SpaceReclaimed += uint64(size)
			}
		}
	}
	writeJSON(w, http.StatusOK, report)
	return nil
}
