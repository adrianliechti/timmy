package cli

import (
	"fmt"
	"math"
	"runtime"
	"strconv"

	gocli "github.com/adrianliechti/go-cli"
	"github.com/adrianliechti/roomette"
	"github.com/docker/go-units"
)

// guestSize is how many CPUs and how much memory a guest has. Zero is the
// default of its kind: that of a container or that of a build.
type guestSize struct {
	cpus   int
	memory int64 // In bytes, a multiple of 64 KiB.
}

// containerSize is the guest of a container of run, or of a service of
// compose run, that sets no other. One CPU starts the fastest, and costs
// the host the least; a guest takes the host's memory only for the pages
// that it uses, but on Windows all of it counts against the commit limit,
// once for every service of a project.
var containerSize = guestSize{cpus: 1, memory: 2 << 30}

// buildSize is the builder's guest that sets no other: half of the host's
// CPUs, and two where it has them, for BuildKit's steps and the compilers
// in them. A guest with more CPUs than the host has free waits for them,
// and every CPU translates the code it runs for itself. Up to 4 GiB of
// memory the guest starts as fast as with less.
func buildSize() guestSize {
	return guestSize{cpus: builderCPUs(runtime.NumCPU()), memory: 4 << 30}
}

// builderCPUs is the builder's CPUs on a host with n.
func builderCPUs(n int) int { return min(max(n/2, min(n, 2)), roomette.MaxCPUs) }

// or returns s with what it does not set taken from defaults.
func (s guestSize) or(defaults guestSize) guestSize {
	if s.cpus == 0 {
		s.cpus = defaults.cpus
	}
	if s.memory == 0 {
		s.memory = defaults.memory
	}
	return s
}

// sizeFlags are --cpus and --memory of run and build.
type sizeFlags struct{ cpus, memory string }

func sizeFrom(cmd *gocli.Command) sizeFlags {
	return sizeFlags{cpus: cmd.String("cpus"), memory: cmd.String("memory")}
}

var (
	builderCPUFlag    = gocli.StringFlag{Name: "cpus", Usage: "CPUs of the builder's guest, up to 16 (default half of the host's)"}
	builderMemoryFlag = gocli.StringFlag{Name: "memory", Usage: "Memory of the builder's guest, such as 8g (default 4g)"}
)

// get returns the size that the flags ask for.
func (s sizeFlags) get() (guestSize, error) {
	var size guestSize
	if s.cpus != "" {
		n, err := strconv.ParseFloat(s.cpus, 64)
		if err != nil {
			return size, fmt.Errorf("invalid --cpus %q, expected a number of CPUs", s.cpus)
		}
		if size.cpus, err = guestCPUs("--cpus", s.cpus, n); err != nil {
			return size, err
		}
	}
	if s.memory != "" {
		n, err := units.RAMInBytes(s.memory)
		if err != nil {
			return size, fmt.Errorf("invalid --memory %q, expected a size such as 512m or 2g", s.memory)
		}
		if size.memory, err = guestMemory("--memory", s.memory, n); err != nil {
			return size, err
		}
	}
	return size, nil
}

// guestCPUs returns the CPUs of a guest for a number of CPUs as Docker takes
// it, which may be a fraction: a guest has whole CPUs, so 1.5 is 2. Zero is
// the default.
func guestCPUs(what, given string, n float64) (int, error) {
	// Docker counts in billionths of a CPU. A float32 of Compose, such as
	// 0.3, is a little more or less than what the file says.
	nano := math.Round(n * 1e9)
	cpus := math.Ceil(nano / 1e9)
	if math.IsNaN(n) || n < 0 || cpus > roomette.MaxCPUs {
		return 0, fmt.Errorf("invalid %s %q, a guest has 1 to %d CPUs", what, given, roomette.MaxCPUs)
	}
	return int(cpus), nil
}

// guestMemory returns the memory of a guest for a number of bytes, rounded
// up to a multiple of 64 KiB, as a guest's memory is. Zero is the default.
func guestMemory(what, given string, n int64) (int64, error) {
	const page = 64 << 10
	if n == 0 {
		return 0, nil
	}
	if n < 0 || n > roomette.MaxMemory {
		return 0, fmt.Errorf("invalid %s %q, a guest has 64 MiB to 128 GiB of memory", what, given)
	}
	n = (n + page - 1) &^ (page - 1)
	if n < roomette.MinMemory {
		return 0, fmt.Errorf("invalid %s %q, a guest has 64 MiB to 128 GiB of memory", what, given)
	}
	return n, nil
}
