package cli

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/adrianliechti/roomette/vsock"
	"github.com/google/go-containerregistry/pkg/authn"
)

// buildctl runs Docker's credential helper protocol inside the VM. The helper
// asks the host keychain for one registry at a time, over a stream to the
// host that no network carries. A build has its own access token, which the
// helper reads from a file that the RUN steps do not see.
func attachBuildAuth(ctx context.Context, sockets *vsock.Device, files map[string][]byte) (func(), error) {
	listener, err := sockets.Listen(0)
	if err != nil {
		return nil, err
	}
	token := rand.Text()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				// For the request alone: looking the credentials up may
				// take as long as a person takes to unlock a keychain.
				c.SetReadDeadline(time.Now().Add(15 * time.Second))
				serveBuildCredential(ctx, c, token, authn.DefaultKeychain)
			}()
		}
	}()
	files["timmy-auth"] = []byte(fmt.Sprintf("port=%d\ntoken=%s\n", listener.Port(), token))
	return func() {
		listener.Close()
		<-done
	}, nil
}

// serveBuildCredential answers one request of the helper: the token and the
// registry, a line each. The answer is a line that says "ok", then the
// credentials as JSON, or a line that says what went wrong.
func serveBuildCredential(ctx context.Context, c io.ReadWriter, token string, keychain authn.Keychain) {
	lines := bufio.NewReader(io.LimitReader(c, 4096))
	got, err := lines.ReadString('\n')
	if err != nil || subtle.ConstantTimeCompare([]byte(strings.TrimSuffix(got, "\n")), []byte(token)) != 1 {
		fmt.Fprintln(c, "unauthorized")
		return
	}
	host, err := lines.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		fmt.Fprintln(c, "invalid registry")
		return
	}
	cred, err := buildCredential(ctx, keychain, strings.TrimSpace(host))
	if err != nil {
		fmt.Fprintln(c, err)
		return
	}
	fmt.Fprintln(c, "ok")
	_ = json.NewEncoder(c).Encode(cred)
}

type buildCredentials struct{ Username, Secret string }

func buildCredential(ctx context.Context, keychain authn.Keychain, host string) (buildCredentials, error) {
	reg, err := loginRegistry(host)
	if host == "" || err != nil {
		return buildCredentials{}, errors.New("invalid registry")
	}
	a, err := authn.Resolve(ctx, keychain, reg)
	if err != nil {
		return buildCredentials{}, errors.New("host credential lookup failed")
	}
	auth, err := authn.Authorization(ctx, a)
	if err != nil {
		return buildCredentials{}, errors.New("host credential lookup failed")
	}
	cred := buildCredentials{auth.Username, auth.Password}
	if auth.IdentityToken != "" {
		cred.Username = "<token>"
		cred.Secret = auth.IdentityToken
	}
	return cred, nil
}
