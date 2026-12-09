//go:build !windows

package cli

import (
	"context"
	"errors"
	"net"
)

func dialPipe(context.Context, string) (net.Conn, error) { return nil, errors.ErrUnsupported }

func pipePrivate(net.Conn) error { return nil }
