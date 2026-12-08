//go:build !windows

package cli

import (
	"errors"
	"net"
)

// listenPipe listens on a named pipe, which only Windows has.
func listenPipe(string) (net.Listener, error) {
	return nil, errors.New("named pipes are Windows's: use --host unix://PATH or tcp://127.0.0.1:PORT")
}
