package cli

import (
	"io"
	"strings"
	"testing"
)

func TestGuestSize(t *testing.T) {
	for args, want := range map[string]guestSize{
		"":                               {},
		"--cpus 2 --memory 1g":           {cpus: 2, memory: 1 << 30},
		"--cpus 1.5 --memory 512m":       {cpus: 2, memory: 512 << 20},
		"--cpus 0.01 --memory 100000000": {cpus: 1, memory: 100007936},
		"--cpus 16 --memory 128g":        {cpus: 16, memory: 128 << 30},
		"--cpus 0 --memory 0":            {},
		"--memory 64MiB":                 {memory: 64 << 20},
	} {
		o, err := parseRun(append(strings.Fields(args), "app"), io.Discard, "timmy")
		if err != nil || o.size != want {
			t.Errorf("run %s: %+v, %v", args, o.size, err)
		}
		b, err := parseBuild(append(strings.Fields(args), t.TempDir()), nil, io.Discard, "timmy")
		if err != nil || b.Size != want {
			t.Errorf("build %s: %+v, %v", args, b.Size, err)
		}
	}
	for host, want := range map[int]int{1: 1, 2: 2, 3: 2, 4: 2, 6: 3, 10: 5, 32: 16, 64: 16} {
		if got := builderCPUs(host); got != want {
			t.Errorf("a host with %d CPUs has a builder of %d, want %d", host, got, want)
		}
	}
	for _, args := range []string{"--cpus 16.5", "--cpus -1", "--cpus two", "--cpus NaN", "--memory 63m", "--memory 129g", "--memory -1g", "--memory lots", "-c 2", "-m 1g"} {
		if _, err := parseRun(append(strings.Fields(args), "app"), io.Discard, "timmy"); err == nil {
			t.Errorf("run accepted %s", args)
		}
		if _, err := parseBuild(append(strings.Fields(args), t.TempDir()), nil, io.Discard, "timmy"); err == nil {
			t.Errorf("build accepted %s", args)
		}
	}
}
