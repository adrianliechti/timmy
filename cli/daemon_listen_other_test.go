//go:build !windows

package cli

import "net"

func pipePrivate(net.Conn) error { return nil }
