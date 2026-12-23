package cli

import (
	"bufio"
	"bytes"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"github.com/adrianliechti/roomette"
	"github.com/adrianliechti/roomette/vsock"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

//go:embed container_files.sh
var containerFilesScript string

//go:embed container_path.sh
var containerPathScript string

func containerInitFiles() map[string][]byte {
	files := initFiles()
	files["timmy-exec"] = []byte(execScript)
	files["timmy-path"] = []byte(containerPathScript)
	return files
}

// guestExecer runs processes in a guest: a container's, or one that has
// the files of a container that does not run.
type guestExecer interface {
	exec(ctx context.Context, p guestProcess) (int, error)
}

// containerFiles calls fn with a guest over the files of a container that
// does not run, which it keeps in dir: the commands that fn has it run find
// them at $TIMMY_ROOT, and what they change stays in the container's delta.
// The container must not start until containerFiles returns.
func (cmd Command) containerFiles(ctx context.Context, state string, img v1.Image, dir string, volumes []volume, readonly bool, fn func(guestExecer) error) error {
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
	image, _, err := cmd.keptRootfs(ctx, state, img, dir, tmp)
	if err != nil {
		return err
	}
	root, closeRoot, err := rootfsOverlay(image, filepath.Join(dir, "rootfs.delta"), true)
	if err != nil {
		return err
	}
	defer closeRoot()
	disks = append(disks, root)
	sockets := vsock.New()
	defer sockets.Close()
	guestCtx, stop := context.WithCancelCause(ctx)
	services := guestServices{ctx: guestCtx, cancel: stop, sockets: sockets}
	defer func() { stop(nil); services.close() }()
	// Use the same shares and mount order as a run. There is no container
	// process here, so the guest installs the binds itself.
	var spec specs.Spec
	var setup strings.Builder
	if err = services.mountVolumes(state, volumes, &spec, &setup); err != nil {
		return err
	}
	if readonly {
		setup.WriteString("mount -o bind \"$root\" \"$root\"\n")
	}
	for _, m := range spec.Mounts {
		fmt.Fprintf(&setup, "mount_volume %s %s\n", shQuote(m.Source), shQuote(m.Destination))
	}
	if readonly {
		setup.WriteString("mount -o remount,bind,ro \"$root\" \"$root\"\n")
	}
	// The guest serves until the host closes the stream that it asks on.
	ready, finished := make(chan struct{}), make(chan struct{})
	if _, err = services.start(5, func(c net.Conn) error {
		if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || line != "START\n" {
			return fmt.Errorf("invalid guest status %q: %v", line, err)
		}
		services.mu.Lock()
		services.control = c
		services.mu.Unlock()
		close(ready)
		<-finished
		services.mu.Lock()
		services.control = nil
		services.mu.Unlock()
		return nil
	}); err != nil {
		return err
	}
	files := containerInitFiles()
	files["timmy-files"] = []byte(containerFilesScript)
	files["timmy-mounts"] = []byte(setup.String())
	files["timmy-job"] = []byte("exec kwbox vsock open " + strings.Join(services.streams, " ") + " -- /bin/bash /run/kw-lower/timmy-files\n")
	var console bytes.Buffer
	ran := make(chan error, 1)
	go func() {
		ran <- roomette.Run(guestCtx, roomette.Config{Kernel: kernel, Console: &console, Disks: disks, Sockets: sockets, Shares: services.mounts, InitFiles: files})
	}()
	select {
	case <-ready:
		err = fn(&services)
		close(finished)
		if runErr := <-ran; err == nil && runErr != nil && ctx.Err() == nil {
			err = fmt.Errorf("the guest of the container's files: %w", runErr)
		}
		return err
	case err = <-ran:
		close(finished)
		if cause := context.Cause(guestCtx); cause != nil {
			return cause
		}
		out := console.Bytes()
		fmt.Fprint(cmd.Stderr, string(out[max(0, len(out)-8192):]))
		return errors.Join(errors.New("the guest of the container's files stopped"), err)
	}
}
