//go:build !windows

package cli

import (
	"context"
	"errors"
	"net"
	"testing"
)

func dialPipe(context.Context, string) (net.Conn, error) { return nil, errors.ErrUnsupported }

func checkPipePrivate(*testing.T, string) {}
