package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	gocli "github.com/adrianliechti/go-cli"
	"github.com/docker/cli/cli/config"
	"github.com/docker/cli/cli/config/configfile"
	"github.com/docker/cli/cli/config/credentials"
	"github.com/docker/cli/cli/config/types"
	"github.com/gofrs/flock"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

// Docker Hub uses different names for login, image references and its v2 API.
func loginRegistry(server string) (name.Registry, error) {
	switch server {
	case "", authn.DefaultAuthKey, "registry-1.docker.io":
		server = name.DefaultRegistry
	}
	return name.NewRegistry(server, name.StrictValidation)
}

func (cmd Command) registryCommand() *gocli.Command {
	return &gocli.Command{
		Name: "registry", Aliases: []string{"r"}, Category: "Images",
		Usage: "Log in to a registry or out of it",
		Commands: []*gocli.Command{
			{
				Name: "login", Usage: "Log in to a registry", ArgsUsage: "[REGISTRY]",
				Flags: []gocli.Flag{
					gocli.StringFlag{Name: "username", Aliases: []string{"u"}, Usage: "Registry username"},
					gocli.StringFlag{Name: "password", Aliases: []string{"p"}, Usage: "Password or access token, or - to read it from stdin"},
					gocli.BoolFlag{Name: "password-stdin", Usage: "Read the password or access token from stdin"},
				},
				Action: cmd.login,
			},
			{Name: "logout", Usage: "Log out of a registry", ArgsUsage: "[REGISTRY]", Action: cmd.logout},
		},
	}
}

func (cmd Command) login(ctx context.Context, f *gocli.Command) error {
	username, password := f.String("username"), f.String("password")
	passwordStdin := f.Bool("password-stdin")
	if f.NArg() > 1 {
		return errors.New("login accepts one registry hostname, optionally with a port")
	}
	reg, err := loginRegistry(f.Args().First())
	if err != nil {
		return err
	}
	if passwordStdin && f.IsSet("password") && password != "-" {
		return errors.New("choose --password or --password-stdin")
	}
	if password == "-" {
		passwordStdin = true
	}
	if (passwordStdin || f.IsSet("password")) && username == "" {
		return errors.New("a password requires --username")
	}

	key := loginKey(reg)
	dir := loginDir()
	tty := hostTerminal(cmd.Stdin, cmd.Stderr, true)
	if username == "" {
		if f.IsSet("username") {
			return errors.New("username is empty")
		}
		cf, err := loginConfig(dir)
		if err != nil {
			return err
		}
		saved, err := cf.GetAuthConfig(key)
		if err != nil {
			return fmt.Errorf("read credentials for %s: %w", reg, err)
		}
		if saved.Password != "" || saved.IdentityToken != "" || saved.RegistryToken != "" {
			if err := verifyLogin(ctx, reg, saved); err == nil {
				fmt.Fprintln(cmd.Stdout, "Login Succeeded")
				return nil
			} else if tty == nil {
				return err
			}
		}
	}
	if username == "" {
		if tty == nil {
			return errors.New("use --username and --password-stdin when logging in from a pipe")
		}
		fmt.Fprint(cmd.Stderr, "Username: ")
		line, err := readLoginLine(ctx, cmd.Stdin)
		if err != nil {
			return err
		}
		username = strings.TrimSpace(line)
	}
	if username == "" {
		return errors.New("username is empty")
	}
	switch {
	case passwordStdin:
		var data bytes.Buffer
		if err := copyInput(ctx, &data, cmd.Stdin); err != nil {
			return err
		}
		password = strings.TrimSuffix(strings.TrimSuffix(data.String(), "\n"), "\r")
	case !f.IsSet("password"):
		if tty == nil {
			return errors.New("use --password-stdin to supply the registry password")
		}
		if err := tty.DisableEcho(); err != nil {
			return err
		}
		fmt.Fprint(cmd.Stderr, "Password: ")
		password, err = readLoginLine(ctx, cmd.Stdin)
		tty.Reset()
		fmt.Fprintln(cmd.Stderr)
		if err != nil {
			return err
		}
	}
	if password == "" {
		return errors.New("password is empty")
	}
	entry := types.AuthConfig{ServerAddress: key, Username: username, Password: password}
	if err := verifyLogin(ctx, reg, entry); err != nil {
		return err
	}
	if err := storeLogin(ctx, dir, entry); err != nil {
		return fmt.Errorf("save credentials for %s: %w", reg, err)
	}
	fmt.Fprintln(cmd.Stdout, "Login Succeeded")
	return nil
}

// loginKey is the name under which Docker saves the credentials of reg.
func loginKey(reg name.Registry) string {
	if reg.RegistryStr() == name.DefaultRegistry {
		return authn.DefaultAuthKey
	}
	return reg.RegistryStr()
}

func loginDir() string {
	if dir := os.Getenv("DOCKER_CONFIG"); dir != "" {
		return dir
	}
	return config.Dir()
}

// logout removes the saved credentials of a registry, also those that an
// older Docker saved under a URL of it.
func (cmd Command) logout(ctx context.Context, f *gocli.Command) error {
	if f.NArg() > 1 {
		return errors.New("logout accepts one registry hostname, optionally with a port")
	}
	reg, err := loginRegistry(f.Args().First())
	if err != nil {
		return err
	}
	key := loginKey(reg)
	keys := []string{key}
	if key != authn.DefaultAuthKey {
		keys = append(keys, "https://"+key, "http://"+key)
	}
	dir := loginDir()
	lock, err := lockLogins(ctx, dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	cf, err := loginConfig(dir)
	if err != nil {
		return err
	}
	found := false
	var unreadable error
	for _, k := range keys {
		store := cf.GetCredentialsStore(k)
		saved, err := store.Get(k)
		// What a helper holds has an entry in config.json as well.
		if _, inFile := cf.AuthConfigs[k]; !inFile {
			if err != nil {
				unreadable = cmp.Or(unreadable, err)
				continue
			}
			if saved.Username == "" && saved.Password == "" && saved.IdentityToken == "" && saved.RegistryToken == "" {
				continue
			}
		}
		// A credential helper that is broken or gone cannot be asked, but
		// the entry in config.json can still go, as in Docker.
		if err := store.Erase(k); err != nil {
			fmt.Fprintf(cmd.Stderr, "Warning: remove credentials for %s: %v\n", reg, err)
			if err := credentials.NewFileStore(cf).Erase(k); err != nil {
				return fmt.Errorf("remove credentials for %s: %w", reg, err)
			}
		}
		found = true
	}
	if !found && unreadable != nil {
		return fmt.Errorf("read credentials for %s: %w", reg, unreadable)
	}
	if !found {
		fmt.Fprintln(cmd.Stdout, "Not logged in to", reg)
		return nil
	}
	fmt.Fprintln(cmd.Stdout, "Removed login credentials for", reg)
	return nil
}

// A terminal in line mode supplies one line per read. End the cancellable
// input pump on newline so an interactive prompt doesn't wait for EOF.
type loginLine struct{ bytes.Buffer }

func (line *loginLine) Write(p []byte) (int, error) {
	if i := bytes.IndexByte(p, '\n'); i >= 0 {
		line.Buffer.Write(p[:i])
		return i + 1, io.EOF
	}
	return line.Buffer.Write(p)
}

func readLoginLine(ctx context.Context, input *os.File) (string, error) {
	var line loginLine
	err := copyInput(ctx, &line, input)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSuffix(line.String(), "\r"), nil
}

func loginConfig(dir string) (*configfile.ConfigFile, error) {
	cf, err := config.Load(dir)
	if err != nil {
		return nil, err
	}
	if !cf.ContainsAuth() {
		cf.CredentialsStore = credentials.DetectDefaultStore(cf.CredentialsStore)
	}
	return cf, nil
}

// lockLogins serializes the changes to config.json, which each save rewrites.
// Read it under the lock so that concurrent logins and logouts for different
// registries preserve each other's entries.
func lockLogins(ctx context.Context, dir string) (*flock.Flock, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	lock := flock.New(filepath.Join(dir, ".timmy-login.lock"))
	if _, err := lock.TryLockContext(ctx, 50*time.Millisecond); err != nil {
		return nil, err
	}
	return lock, nil
}

func storeLogin(ctx context.Context, dir string, entry types.AuthConfig) error {
	lock, err := lockLogins(ctx, dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	cf, err := loginConfig(dir)
	if err != nil {
		return err
	}
	return cf.GetCredentialsStore(entry.ServerAddress).Store(entry)
}

func verifyLogin(ctx context.Context, reg name.Registry, entry types.AuthConfig) error {
	auth := authn.FromConfig(authn.AuthConfig{
		Username: entry.Username, Password: entry.Password, IdentityToken: entry.IdentityToken, RegistryToken: entry.RegistryToken,
	})
	rt, err := transport.NewWithContext(ctx, reg, auth, remote.DefaultTransport, nil)
	if err != nil {
		return fmt.Errorf("login to %s: %w", reg, err)
	}
	// The transport negotiates Basic or Bearer. For Basic the credential
	// check happens on this authenticated request, after the initial ping.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+reg.RegistryStr()+"/v2/", nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Transport: rt}).Do(req)
	if err != nil {
		return fmt.Errorf("login to %s: %w", reg, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("login to %s: %s", reg, resp.Status)
	}
	return nil
}
