package cli

import (
	"archive/tar"
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/adrianliechti/roomette"
	"github.com/adrianliechti/roomette/vsock"
	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
)

//go:embed worker.sh
var workerScript string

//go:embed runtime.sh
var runtimeScript []byte

// hostCertificates are the certificate authorities that the host trusts.
// Tests replace it.
var hostCertificates = roomette.HostCertificates

//go:embed guest-init.sh
var guestInit []byte

func (cmd Command) runGuest(ctx context.Context, j job, stdout io.Writer) error {
	state := filepath.Dir(j.Disk)
	tmp, err := os.MkdirTemp(state, ".guest-")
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
	size := j.Size.or(buildSize())
	cfg := roomette.Config{Kernel: kernel, Console: cmd.Stderr, CPUs: size.cpus, Memory: size.memory}
	// BuildKit trusts the host's certificate authorities too, such as a
	// company's, when it pulls images and fetches files.
	cfg.Certificates, _ = hostCertificates()
	if j.Build != nil {
		if err = prepareCacheDisk(j.Disk, tmp, kernel); err != nil {
			return err
		}
	}
	if err = disks.open(j.Disk, false, 0); err != nil {
		return err
	}
	input := filepath.Join(tmp, "input.tar")
	f, err := os.Create(input)
	if err != nil {
		return err
	}
	if j.Build != nil {
		err = writeContext(ctx, j, f, tmp)
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if err = disks.open(input, true, 0); err != nil {
		return err
	}
	result := filepath.Join(tmp, "result.tar")
	if err = os.WriteFile(result, nil, 0600); err != nil {
		return err
	}
	if err = disks.open(result, false, 64<<30); err != nil {
		return err
	}
	cfg.InitFiles = initFiles()
	if j.Build != nil {
		// BuildKit pulls and fetches through the host's proxy servers, and
		// runs as many steps at once as the guest has CPUs.
		args := append([]string{"env"}, roomette.Proxies(os.Environ())...)
		args = append(args, fmt.Sprintf("TIMMY_CPUS=%d", cfg.CPUs), "TIMMY_PLATFORMS="+builderPlatforms())
		// RUN steps trust the host's certificate authorities too, unless
		// the build keeps them out.
		if !j.NoHostCertificates {
			args = append(args, "TIMMY_RUN_CERTIFICATES=1")
		}
		args = append(append(args, "/bin/sh", "/run/kw-lower/timmy-worker"), j.Build...)
		quoted := make([]string, len(args))
		for i, arg := range args {
			quoted[i] = shQuote(arg)
		}
		if err := addBuilderFiles(cfg.InitFiles); err != nil {
			return err
		}
		cfg.InitFiles["timmy-job"] = []byte("exec " + strings.Join(quoted, " ") + "\n")
	} else {
		cfg.InitFiles["timmy-job"] = []byte("[ -x /usr/bin/docker ] || { echo 'No legacy Docker image store in this guest' >&2; exit 1; }\nexec /usr/local/bin/docker image save " + shQuote(j.LegacyTag) + " >/dev/vdd\n")
	}
	if j.Dockerfile != nil {
		cfg.InitFiles["timmy-Dockerfile"] = j.Dockerfile
	}
	if j.Ignore != nil {
		cfg.InitFiles["timmy-ignore"] = *j.Ignore
	}
	cfg.Disks = disks
	cfg.Network, err = roomette.NewNetwork(context.WithoutCancel(ctx))
	if err != nil {
		return err
	}
	defer cfg.Network.Close()
	if j.Build != nil {
		cfg.Sockets = vsock.New()
		defer cfg.Sockets.Close()
		closeAuth, err := attachBuildAuth(ctx, cfg.Sockets, cfg.InitFiles)
		if err != nil {
			return err
		}
		defer closeAuth()
	}
	fmt.Fprintln(cmd.Stderr, "Starting Roomette builder…")
	if err = roomette.Run(ctx, cfg); err != nil {
		return err
	}
	// The guest's writes may have moved the file's offset: on Windows a
	// write at an offset of a synchronous handle moves it too.
	out := disks[3].File
	if _, err = out.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if j.Build == nil {
		_, err = io.Copy(stdout, out)
		return err
	}
	return extractResult(out, j.Result)
}

// builderPlatforms are the platforms of BuildKit's worker, the host's
// first: what a build that names none is for.
func builderPlatforms() string {
	return hostPlatform().String() + " " + otherPlatform(hostPlatform()).String()
}

func prepareCacheDisk(path, tmp string, kernel []byte) error {
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		return err
	}
	template, err := roomette.DataDiskTemplate(kernel)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(tmp, "disk-")
	if err != nil {
		return err
	}
	err = sizeSparseDisk(f, 64<<30)
	if err == nil {
		err = roomette.Seed(f, template)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }

func writeContext(ctx context.Context, j job, dst io.Writer, work string) error {
	root, err := filepath.EvalSymlinks(j.ContextDir)
	if err != nil {
		return err
	}
	// Use Docker's parser. BuildKit also applies these rules in the guest.
	ignore := j.Ignore
	if ignore == nil {
		for _, name := range []string{"Dockerfile.dockerignore", ".dockerignore"} {
			if name == "Dockerfile.dockerignore" && j.Dockerfile != nil {
				continue
			}
			data, err := os.ReadFile(filepath.Join(root, name))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return err
			}
			ignore = &data
			break
		}
	}
	var patterns []string
	if ignore != nil {
		patterns, err = ignorefile.ReadAll(bytes.NewReader(*ignore))
		if err != nil {
			return err
		}
	}
	matcher, err := patternmatcher.New(patterns)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(dst)
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if path == root {
			return nil
		}
		// An explicitly configured state directory can itself be inside CONTEXT.
		if d.IsDir() && (path == work || path == j.Result || path == filepath.Dir(j.Disk)) {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel != "Dockerfile" && rel != ".dockerignore" && rel != "Dockerfile.dockerignore" {
			excluded, err := matcher.MatchesOrParentMatches(rel)
			if err != nil {
				return err
			}
			if excluded {
				if d.IsDir() && !matcher.Exclusions() {
					return filepath.SkipDir
				}
				return nil
			}
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSocket != 0 {
			return nil
		}
		target := ""
		if info.Mode()&os.ModeSymlink != 0 {
			target, err = os.Readlink(path)
			if err != nil {
				return err
			}
		}
		h, err := tar.FileInfoHeader(info, target)
		if err != nil {
			return err
		}
		h.Name = filepath.ToSlash(rel)
		h.Mode = contextMode(h.Mode)
		if err = tw.WriteHeader(h); err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.CopyN(tw, f, info.Size())
		return err
	})
	if err != nil {
		return err
	}
	return tw.Close()
}

// contextMode is the mode that a file of the build context has in the
// guest. Windows has no execute bit to keep: there files and directories
// are executable, and only their owner writes them, as Docker's CLI makes
// them.
func contextMode(mode int64) int64 {
	if runtime.GOOS != "windows" {
		return mode
	}
	return mode&0o755 | 0o111
}

func extractResult(r io.Reader, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.FromSlash(strings.TrimPrefix(h.Name, "./"))
		if name == "" || name == "." {
			continue
		}
		if !filepath.IsLocal(name) {
			return fmt.Errorf("invalid OCI export path %q", name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err = root.MkdirAll(name, 0700); err != nil {
				return err
			}
		case tar.TypeReg:
			if err = root.MkdirAll(filepath.Dir(name), 0700); err != nil {
				return err
			}
			f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, tr)
			if e := f.Close(); err == nil {
				err = e
			}
			if err != nil {
				return err
			}
		default:
			return fmt.Errorf("invalid OCI export entry %q", name)
		}
	}
}

type guestDisks []roomette.Disk

func (disks *guestDisks) close() {
	for _, d := range *disks {
		if d.File != nil {
			d.File.Close()
		}
	}
}
func (disks *guestDisks) open(path string, readonly bool, capacity int64) error {
	flag := os.O_RDONLY
	if !readonly {
		flag = os.O_RDWR
	}
	f, err := os.OpenFile(path, flag, 0600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	if capacity == 0 {
		capacity = max(512, (info.Size()+511)&^511)
	}
	// A guest flush does not wait for the drive to empty its cache, which
	// takes milliseconds on macOS. After a power failure the file systems
	// are still consistent, but the newest writes may be missing.
	*disks = append(*disks, roomette.Disk{File: f, Size: capacity, ReadOnly: readonly, Sync: roomette.SyncOrdered})
	return nil
}

// addBuilderFiles adds to the init files of a guest the scripts that BuildKit's
// worker needs: the worker itself, and the runtime that it puts between
// BuildKit and crun. A guest that builds, for timmy build or for timmy
// daemon, has both, and the registry mirrors for BuildKit's configuration.
func addBuilderFiles(files map[string][]byte) error {
	mirrors, err := loadMirrors()
	if err != nil {
		return err
	}
	files["timmy-worker"] = []byte(workerScript)
	files["timmy-runtime"] = runtimeScript
	if registries := mirrors.buildkitRegistries(); len(registries) != 0 {
		files["timmy-registries"] = registries
	}
	return nil
}

func initFiles() map[string][]byte {
	return map[string][]byte{
		"kw/layer/usr/local/sbin/":        nil,
		"kw/layer/usr/local/sbin/kw-init": guestInit,
		// An invalid distro normally boots an interactive rescue shell. End a
		// headless build with a diagnostic instead of waiting for console input.
		"etc/inittab":  []byte("::sysinit:/bin/sh /timmy-rescue\n"),
		"timmy-rescue": []byte("echo 'Failed to mount the Roomette guest distro' >&2\n[ ! -f /run/kw-overlay.msg ] || /bin/busybox cat /run/kw-overlay.msg >&2\nexec /bin/busybox halt -f\n"),
	}
}
