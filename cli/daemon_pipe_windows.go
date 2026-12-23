package cli

import (
	"context"
	"net"
	"os/user"
	"strings"

	"github.com/Microsoft/go-winio"
)

func dialPipe(ctx context.Context, path string) (net.Conn, error) {
	return winio.DialPipeContext(ctx, strings.ReplaceAll(path, "/", `\`))
}

// listenPipe listens on a named pipe, as Docker Desktop's
// npipe:////./pipe/docker_engine. Only the user who runs the daemon may
// open it: whoever reaches the API runs containers with the user's files.
func listenPipe(path string) (net.Listener, error) {
	config := &winio.PipeConfig{InputBufferSize: 65536, OutputBufferSize: 65536}
	if u, err := user.Current(); err == nil {
		config.SecurityDescriptor = "D:P(A;;GA;;;" + u.Uid + ")"
	}
	return winio.ListenPipe(strings.ReplaceAll(path, "/", `\`), config)
}
