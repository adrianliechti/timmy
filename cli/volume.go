package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"text/tabwriter"
	"time"

	gocli "github.com/adrianliechti/go-cli"
	"github.com/docker/go-units"
	"github.com/gofrs/flock"
)

// A volume is a directory below volumes in the state directory. Its lock,
// below volumes/.locks, is shared by each container that mounts it, and held
// alone while it is deleted.
type volumeInfo struct {
	Name   string `json:"name"`
	Source string `json:"source"` // The directory on the host.
	Size   int64  `json:"size"`
}

var errNoVolume = errors.New("no volume")

func (cmd Command) volumeCommand() *gocli.Command {
	return &gocli.Command{
		Name: "volume", Aliases: []string{"v"}, Category: "Containers", Usage: "Manage volumes",
		Commands: []*gocli.Command{
			{Name: "create", Usage: "Create a volume", ArgsUsage: "NAME", ValidateArgs: gocli.ExactArgs(1), Action: cmd.volumeAction},
			{
				Name: "list", Aliases: []string{"ls"}, Usage: "List volumes", ValidateArgs: gocli.ExactArgs(0), Action: cmd.volumeAction,
				Flags: []gocli.Flag{
					gocli.BoolFlag{Name: "quiet", Aliases: []string{"q"}, Usage: "Only print the volume names"},
					gocli.StringFlag{Name: "format", Value: "table", Usage: "Output format (table or json)"},
				},
			},
			{Name: "inspect", Usage: "Show volumes in JSON", ArgsUsage: "NAME [NAME...]", ValidateArgs: gocli.MinimumArgs(1), Action: cmd.volumeAction},
			{
				Name: "delete", Aliases: []string{"rm"}, Usage: "Delete volumes", ArgsUsage: "[NAME...]", Action: cmd.volumeAction,
				Flags: []gocli.Flag{gocli.BoolFlag{Name: "all", Aliases: []string{"a"}, Usage: "Delete all volumes"}},
			},
			{Name: "prune", Usage: "Delete the volumes that no running container uses", ValidateArgs: gocli.ExactArgs(0), Action: cmd.volumeAction},
		},
	}
}

func (cmd Command) volumeAction(_ context.Context, f *gocli.Command) error {
	state, err := stateDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(state, "volumes")
	if f.Name == "create" || f.Name == "delete" || f.Name == "prune" {
		// Only the user may read the state, as every other command makes it.
		if err := os.MkdirAll(state, 0700); err != nil {
			return err
		}
	}
	for _, name := range f.Args() {
		if !volumeName.MatchString(name) || !filepath.IsLocal(name) {
			return fmt.Errorf("invalid volume name %q", name)
		}
	}
	switch f.Name {
	case "create":
		return cmd.createVolume(dir, f.Args().First())
	case "list":
		volumes, err := listVolumes(dir)
		if err != nil {
			return err
		}
		return writeVolumes(cmd.Stdout, volumes, f.String("format"), f.Bool("quiet"))
	case "inspect":
		return cmd.inspectVolumes(dir, f.Args())
	case "delete":
		if f.Bool("all") == f.Args().Present() {
			return errors.New("specify either volume names or --all")
		}
		names := f.Args()
		if f.Bool("all") {
			if names, err = volumeNames(dir); err != nil {
				return err
			}
		}
		return cmd.deleteVolumes(dir, names, false)
	case "prune":
		names, err := volumeNames(dir)
		if err != nil {
			return err
		}
		return cmd.deleteVolumes(dir, names, true)
	}
	return fmt.Errorf("unknown volume command %q", f.Name)
}

func (cmd Command) createVolume(dir, name string) error {
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	if err := os.Mkdir(filepath.Join(dir, name), 0755); errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("volume %s already exists", name)
	} else if err != nil {
		return err
	}
	fmt.Fprintln(cmd.Stdout, name)
	return nil
}

// volumeNames returns the names of the volumes in dir, sorted.
func volumeNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() && volumeName.MatchString(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

func describeVolume(dir, name string) (volumeInfo, error) {
	info := volumeInfo{Name: name, Source: filepath.Join(dir, name)}
	stat, err := os.Stat(info.Source)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !stat.IsDir()) {
		return info, fmt.Errorf("%w %s", errNoVolume, name)
	}
	if err != nil {
		return info, err
	}
	info.Size = treeSize(info.Source)
	return info, nil
}

func listVolumes(dir string) ([]volumeInfo, error) {
	names, err := volumeNames(dir)
	if err != nil {
		return nil, err
	}
	volumes := []volumeInfo{}
	for _, name := range names {
		info, err := describeVolume(dir, name)
		if errors.Is(err, errNoVolume) {
			continue // Deleted since.
		}
		if err != nil {
			return nil, err
		}
		volumes = append(volumes, info)
	}
	return volumes, nil
}

func writeVolumes(out io.Writer, volumes []volumeInfo, format string, quiet bool) error {
	switch format {
	case "json":
		return json.NewEncoder(out).Encode(volumes)
	case "", "table":
	default:
		return fmt.Errorf("unsupported format %q, use table or json", format)
	}
	if quiet {
		for _, v := range volumes {
			fmt.Fprintln(out, v.Name)
		}
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tSIZE")
	for _, v := range volumes {
		fmt.Fprintf(w, "%s\t%s\n", v.Name, units.HumanSizeWithPrecision(float64(v.Size), 3))
	}
	return w.Flush()
}

// inspectVolumes prints the volumes that are there as a JSON array, and
// returns an error for the others.
func (cmd Command) inspectVolumes(dir string, names []string) error {
	volumes := []volumeInfo{}
	var failed []error
	for _, name := range names {
		info, err := describeVolume(dir, name)
		if err != nil {
			failed = append(failed, err)
			continue
		}
		volumes = append(volumes, info)
	}
	data, err := json.MarshalIndent(volumes, "", "  ")
	if err != nil {
		return err
	}
	fmt.Fprintln(cmd.Stdout, string(data))
	return errors.Join(failed...)
}

// deleteVolumes deletes the named volumes. One that a running container uses
// is an error, or with prune passed over.
func (cmd Command) deleteVolumes(dir string, names []string, prune bool) error {
	var failed []error
	var freed int64
	deleted := 0
	for _, name := range names {
		// A lock is only made for a volume that is there.
		if _, err := describeVolume(dir, name); err != nil {
			failed = append(failed, err)
			continue
		}
		lock, err := lockVolume(dir, name)
		if err != nil {
			failed = append(failed, err)
			continue
		}
		locked, err := lock.TryLock()
		if err != nil || !locked {
			lock.Close()
			if err != nil || !prune {
				failed = append(failed, cmp.Or(err, fmt.Errorf("volume %s is in use by a running container", name)))
			}
			continue
		}
		size, err := removeVolume(dir, name)
		// The lock file stays: another process may be waiting for it.
		lock.Close()
		if err != nil {
			failed = append(failed, err)
			continue
		}
		freed += size
		deleted++
		fmt.Fprintln(cmd.Stdout, name)
	}
	if deleted > 0 || prune {
		fmt.Fprintf(cmd.Stderr, "Reclaimed %s of disk space\n", units.HumanSizeWithPrecision(float64(freed), 3))
	}
	return errors.Join(failed...)
}

// removeVolume deletes a volume and returns the size of its files. A
// container may have taken away the permission to change a directory, which
// is given back to delete it.
func removeVolume(dir, name string) (int64, error) {
	info, err := describeVolume(dir, name)
	if err != nil {
		return 0, err
	}
	if err := os.RemoveAll(info.Source); err != nil {
		filepath.WalkDir(info.Source, func(path string, entry fs.DirEntry, err error) error {
			if err == nil && entry.IsDir() {
				os.Chmod(path, 0700)
			}
			return nil
		})
		if err := os.RemoveAll(info.Source); err != nil {
			return 0, err
		}
	}
	return info.Size, nil
}

// lockVolume returns the lock of a volume, which it does not take.
func lockVolume(dir, name string) (*flock.Flock, error) {
	locks := filepath.Join(dir, ".locks")
	if err := os.MkdirAll(locks, 0755); err != nil {
		return nil, err
	}
	return flock.New(filepath.Join(locks, name)), nil
}

// useVolume shares the lock of a volume with the other containers that use
// it, until the container that it returns the lock for has ended.
func useVolume(ctx context.Context, dir, name string) (*flock.Flock, error) {
	lock, err := lockVolume(dir, name)
	if err != nil {
		return nil, err
	}
	if _, err := lock.TryRLockContext(ctx, 50*time.Millisecond); err != nil {
		return nil, fmt.Errorf("volume %s: %w", name, err)
	}
	return lock, nil
}

// treeSize is the size of the files below dir, as far as it can be read.
func treeSize(dir string) (size int64) {
	filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() {
			if info, err := entry.Info(); err == nil {
				size += info.Size()
			}
		}
		return nil
	})
	return size
}
