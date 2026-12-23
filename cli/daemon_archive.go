package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

// docker cp works with the files of a container by a process of a guest
// that has them at $TIMMY_ROOT: the container's own guest, below the root of
// its process, while it runs, or else a guest of their own, over its image's
// disk and its delta, which the container waits for to start.

// pathStat is what Docker says of a path of a container in the header
// X-Docker-Container-Path-Stat.
type pathStat struct {
	Name       string      `json:"name"`
	Size       int64       `json:"size"`
	Mode       os.FileMode `json:"mode"`
	Mtime      time.Time   `json:"mtime"`
	LinkTarget string      `json:"linkTarget"`
}

// withFiles calls fn with a guest that has the files of c: its own while it
// runs, or else one over them that c waits for before it starts.
func (d *daemon) withFiles(ctx context.Context, c *daemonContainer, fn func(guestExecer) error) error {
	c.mu.Lock()
	for {
		switch {
		case c.gone:
			c.mu.Unlock()
			return notFound("No such container: %s", c.rec.ID)
		case c.run != nil && c.run.guest != nil:
			guest := c.run.guest
			c.mu.Unlock()
			return fn(guest)
		case c.run == nil && c.files == nil:
			files := make(chan struct{})
			c.files = files
			ref, platform := c.rec.ImageID, c.rec.Platform
			host, started := c.rec.HostConfig, !c.rec.State.StartedAt.IsZero()
			c.mu.Unlock()
			defer func() {
				c.mu.Lock()
				c.files = nil
				close(files)
				c.mu.Unlock()
			}()
			mounts, _, err := d.containerMounts(host)
			if err != nil {
				return err
			}
			// Temporary mounts and the API socket live only for a run.
			volumes, _ := d.splitVolumes(mounts)
			if started {
				// An application may have deliberately emptied a volume.
				for i := range volumes {
					volumes[i].nocopy = true
				}
			}
			_, img, err := d.localImage(ref, &platform)
			if err != nil {
				return err
			}
			cmd := Command{Name: d.cmd.Name, Stdout: io.Discard, Stderr: d.cmd.Stderr}
			return cmd.containerFiles(ctx, d.state, img, c.dir, volumes, host.ReadonlyRootfs, fn)
		}
		// The container starts or stops, or another request has its files.
		wait := c.changed
		if c.files != nil {
			wait = c.files
		}
		c.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
		c.mu.Lock()
	}
}

// archivePath reads the path parameter of an archive request.
func archivePath(r *http.Request) (string, error) {
	p := r.URL.Query().Get("path")
	if p == "" {
		return "", badRequest("path is required")
	}
	if !path.IsAbs(p) {
		p = "/" + p
	}
	return p, nil
}

// Split off the entry that tar and stat must not dereference. Docker uses
// a trailing /. to copy a directory's contents without the directory.
func archiveEntry(p string) (dir, name string) {
	clean := path.Clean(p)
	if clean == "/" || strings.HasSuffix(p, "/.") {
		return clean, "."
	}
	return path.Split(clean)
}

// Resolve absolute links in the container, including links to a volume.
func archiveDir(dir string) string {
	return fmt.Sprintf(`. /run/kw-lower/timmy-path && container_path "$TIMMY_ROOT" %s && cd "$TIMMY_ROOT/$resolved" || exit 44; `, shQuote(dir))
}

// statPath asks the guest about a path of the container.
func statPath(r *http.Request, guest guestExecer, p string) (pathStat, error) {
	var out strings.Builder
	dir, name := archiveEntry(p)
	script := archiveDir(dir) + fmt.Sprintf(`f=./%s; stat -c '%%s %%f %%Y' "$f" || exit 44; readlink -n "$f" || true`, shQuote(name))
	code, err := guest.exec(r.Context(), guestProcess{command: script, stdout: &out})
	if err != nil {
		return pathStat{}, err
	}
	if code == 44 {
		return pathStat{}, notFound("Could not find the file %s in container", p)
	}
	if code != 0 {
		return pathStat{}, fmt.Errorf("stat %s: exit status %d", p, code)
	}
	line, target, _ := strings.Cut(out.String(), "\n")
	fields := strings.Fields(line)
	if len(fields) != 3 {
		return pathStat{}, fmt.Errorf("stat %s: %q", p, out.String())
	}
	size, _ := strconv.ParseInt(fields[0], 10, 64)
	raw, _ := strconv.ParseUint(fields[1], 16, 32)
	mtime, _ := strconv.ParseInt(fields[2], 10, 64)
	mode := os.FileMode(raw & 0777)
	switch raw & 0170000 {
	case 0040000:
		mode |= os.ModeDir
	case 0120000:
		mode |= os.ModeSymlink
	}
	return pathStat{Name: path.Base(p), Size: size, Mode: mode, Mtime: time.Unix(mtime, 0), LinkTarget: target}, nil
}

func setPathStat(w http.ResponseWriter, s pathStat) {
	data, _ := json.Marshal(s)
	w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString(data))
}

func (d *daemon) statArchive(w http.ResponseWriter, r *http.Request) error {
	c, err := d.findContainer(r.PathValue("id"))
	if err != nil {
		return err
	}
	p, err := archivePath(r)
	if err != nil {
		return err
	}
	return d.withFiles(r.Context(), c, func(guest guestExecer) error {
		s, err := statPath(r, guest, p)
		if err != nil {
			return err
		}
		setPathStat(w, s)
		w.WriteHeader(http.StatusOK)
		return nil
	})
}

func (d *daemon) getArchive(w http.ResponseWriter, r *http.Request) error {
	c, err := d.findContainer(r.PathValue("id"))
	if err != nil {
		return err
	}
	p, err := archivePath(r)
	if err != nil {
		return err
	}
	return d.withFiles(r.Context(), c, func(guest guestExecer) error {
		s, err := statPath(r, guest, p)
		if err != nil {
			return err
		}
		setPathStat(w, s)
		dir, name := archiveEntry(p)
		out := &lazyHeader{w: w, contentType: "application/x-tar"}
		script := archiveDir(dir) + "tar --numeric-owner -c -- " + shQuote(name)
		var errors strings.Builder
		code, err := guest.exec(r.Context(), guestProcess{command: script, stdout: out, stderr: &errors})
		if err == nil && code != 0 {
			err = fmt.Errorf("copy %s: %s", p, strings.TrimSpace(errors.String()))
		}
		if err != nil && !out.wrote {
			return err
		}
		return nil
	})
}

// putArchive unpacks an archive into a directory of the container.
func (d *daemon) putArchive(w http.ResponseWriter, r *http.Request) error {
	c, err := d.findContainer(r.PathValue("id"))
	if err != nil {
		return err
	}
	p, err := archivePath(r)
	if err != nil {
		return err
	}
	return d.withFiles(r.Context(), c, func(guest guestExecer) error {
		script := archiveDir(p) + "tar --numeric-owner -x"
		var errors strings.Builder
		code, err := guest.exec(r.Context(), guestProcess{command: script, stdin: r.Body, stderr: &errors})
		if err != nil {
			return err
		}
		switch code {
		case 0:
		case 44:
			return notFound("Could not find the file %s in container %s", p, c.rec.Name)
		default:
			return badRequest("copy to %s: %s", p, strings.TrimSpace(errors.String()))
		}
		w.WriteHeader(http.StatusOK)
		return nil
	})
}
