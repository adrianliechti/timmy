package cli

import (
	"archive/tar"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// docker cp works with the files of a container that runs, by a process of
// its guest that sees them below /proc/PID/root, and into one that does not
// run by an archive that its next start unpacks. What docker cp learns of
// the paths of one that does not run are its image's.

// pathStat is what Docker says of a path of a container in the header
// X-Docker-Container-Path-Stat.
type pathStat struct {
	Name       string      `json:"name"`
	Size       int64       `json:"size"`
	Mode       os.FileMode `json:"mode"`
	Mtime      time.Time   `json:"mtime"`
	LinkTarget string      `json:"linkTarget"`
}

// runningGuestOf returns the guest of a container that runs.
func (c *daemonContainer) runningGuestOf() (runningGuest, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.run == nil || c.run.guest == nil {
		return nil, conflict("container %s is not running: timmy copies files of a container while it runs", c.rec.Name)
	}
	return c.run.guest, nil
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

// statPath asks the guest about a path of the container.
func statPath(r *http.Request, guest runningGuest, p string) (pathStat, error) {
	var out strings.Builder
	script := fmt.Sprintf(`cd /proc/$TIMMY_PID/root && f=.%s && [ -e "$f" -o -L "$f" ] || exit 44; stat -c '%%s %%f %%Y' "$f"; readlink "$f" || true`, shQuote(p))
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
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	fields := strings.Fields(lines[0])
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
	s := pathStat{Name: path.Base(p), Size: size, Mode: mode, Mtime: time.Unix(mtime, 0)}
	if len(lines) > 1 {
		s.LinkTarget = lines[1]
	}
	return s, nil
}

// statImagePath says what the image of a container has at a path: its files
// before any run of the container changed them.
func (d *daemon) statImagePath(c *daemonContainer, p string) (pathStat, error) {
	c.mu.Lock()
	ref, platform := c.rec.ImageID, c.rec.Platform
	c.mu.Unlock()
	want := strings.TrimPrefix(path.Clean(p), "/")
	if want == "" {
		return pathStat{Name: "/", Mode: os.ModeDir | 0755}, nil
	}
	_, img, err := d.localImage(ref, &platform)
	if err != nil {
		return pathStat{}, err
	}
	archive, err := flatRootfs(d.state, img)
	if err != nil {
		return pathStat{}, err
	}
	f, err := os.Open(archive)
	if err != nil {
		return pathStat{}, err
	}
	defer f.Close()
	parent := false
	for tr := tar.NewReader(f); ; {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return pathStat{}, err
		}
		name := strings.TrimPrefix(path.Clean("/"+h.Name), "/")
		if name == want {
			return pathStat{Name: path.Base(p), Size: h.Size, Mode: h.FileInfo().Mode(), Mtime: h.ModTime, LinkTarget: h.Linkname}, nil
		}
		parent = parent || strings.HasPrefix(name, want+"/")
	}
	if parent {
		return pathStat{Name: path.Base(p), Mode: os.ModeDir | 0755}, nil
	}
	return pathStat{}, notFound("Could not find the file %s in container %s", p, c.id())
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
	var s pathStat
	if guest, running := c.runningGuestOf(); running == nil {
		s, err = statPath(r, guest, p)
	} else {
		s, err = d.statImagePath(c, p)
	}
	if err != nil {
		return err
	}
	setPathStat(w, s)
	w.WriteHeader(http.StatusOK)
	return nil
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
	guest, err := c.runningGuestOf()
	if err != nil {
		return err
	}
	s, err := statPath(r, guest, p)
	if err != nil {
		return err
	}
	setPathStat(w, s)
	dir, name := path.Split(path.Clean(p))
	if name == "" {
		dir, name = "/", "."
	}
	out := &lazyHeader{w: w, contentType: "application/x-tar"}
	script := fmt.Sprintf(`cd /proc/$TIMMY_PID/root && tar --numeric-owner -c -C .%s %s`, shQuote(dir), shQuote(name))
	var errors strings.Builder
	code, err := guest.exec(r.Context(), guestProcess{command: script, stdout: out, stderr: &errors})
	if err == nil && code != 0 {
		err = fmt.Errorf("copy %s: %s", p, strings.TrimSpace(errors.String()))
	}
	if err != nil && !out.wrote {
		return err
	}
	return nil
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
	c.mu.Lock()
	running := c.run != nil && c.run.guest != nil
	var guest runningGuest
	if running {
		guest = c.run.guest
	}
	c.mu.Unlock()
	if !running {
		return c.addCopy(r.Body, p, w)
	}
	script := fmt.Sprintf(`cd /proc/$TIMMY_PID/root && f=.%s && { [ -d "$f" ] || exit 44; } && tar --numeric-owner -x -C "$f"`, shQuote(p))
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
}

// addCopy keeps an archive for a container that does not run, which its
// next start unpacks, as Testcontainers gives a container its files before
// it starts.
func (c *daemonContainer) addCopy(body io.Reader, dir string, w http.ResponseWriter) error {
	copies := filepath.Join(c.dir, "copies")
	if err := os.MkdirAll(copies, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(copies, "*.tar")
	if err != nil {
		return err
	}
	_, err = io.Copy(f, body)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(f.Name())
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rec.Copies = append(c.rec.Copies, archiveCopy{Archive: f.Name(), Dir: dir})
	if err := c.saveLocked(); err != nil {
		return err
	}
	w.WriteHeader(http.StatusOK)
	return nil
}
