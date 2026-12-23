package cli

import (
	"fmt"
	"slices"
	"strings"

	specs "github.com/opencontainers/runtime-spec/specs-go"
)

// These are the capabilities of the guest's Linux kernel, on every host.
// The default set is the one Timmy gives a container without any flags.
var defaultCapabilities = []string{
	"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_FOWNER", "CAP_FSETID", "CAP_KILL",
	"CAP_SETGID", "CAP_SETUID", "CAP_SETPCAP", "CAP_NET_BIND_SERVICE",
	"CAP_SYS_CHROOT", "CAP_MKNOD", "CAP_AUDIT_WRITE", "CAP_SETFCAP",
}

var allCapabilities = slices.Concat(defaultCapabilities, []string{
	"CAP_DAC_READ_SEARCH", "CAP_LINUX_IMMUTABLE", "CAP_NET_BROADCAST", "CAP_NET_ADMIN",
	"CAP_NET_RAW", "CAP_IPC_LOCK", "CAP_IPC_OWNER", "CAP_SYS_MODULE", "CAP_SYS_RAWIO",
	"CAP_SYS_PTRACE", "CAP_SYS_PACCT", "CAP_SYS_ADMIN", "CAP_SYS_BOOT", "CAP_SYS_NICE",
	"CAP_SYS_RESOURCE", "CAP_SYS_TIME", "CAP_SYS_TTY_CONFIG", "CAP_LEASE", "CAP_AUDIT_CONTROL",
	"CAP_MAC_OVERRIDE", "CAP_MAC_ADMIN", "CAP_SYSLOG", "CAP_WAKE_ALARM", "CAP_BLOCK_SUSPEND",
	"CAP_AUDIT_READ", "CAP_PERFMON", "CAP_BPF", "CAP_CHECKPOINT_RESTORE",
})

// guestCapabilities accepts Docker's names with or without CAP_. Dropping
// ALL and adding a few, or adding ALL and dropping a few, selects a subset.
func guestCapabilities(privileged bool, add, drop []string) ([]string, error) {
	normalize := func(names []string) (map[string]bool, error) {
		set := map[string]bool{}
		for _, name := range names {
			c := strings.ToUpper(name)
			if c != "ALL" {
				c = "CAP_" + strings.TrimPrefix(c, "CAP_")
				if !slices.Contains(allCapabilities, c) {
					return nil, fmt.Errorf("unknown Linux capability %q", name)
				}
			}
			set[c] = true
		}
		return set, nil
	}
	plus, err := normalize(add)
	if err != nil {
		return nil, err
	}
	minus, err := normalize(drop)
	if err != nil {
		return nil, err
	}
	if privileged {
		return allCapabilities, nil
	}
	caps := []string{}
	for _, c := range allCapabilities {
		include := slices.Contains(defaultCapabilities, c)
		if plus["ALL"] || minus["ALL"] {
			include = plus["ALL"]
		}
		if plus[c] || include && !minus[c] {
			caps = append(caps, c)
		}
	}
	return caps, nil
}

// Keep the bounding set for every user. Only root starts with the
// capabilities effective and permitted, including when exec changes user.
func processCapabilities(uid uint32, caps []string) *specs.LinuxCapabilities {
	c := &specs.LinuxCapabilities{Bounding: caps}
	if uid == 0 {
		c.Effective, c.Permitted = caps, caps
	}
	return c
}
