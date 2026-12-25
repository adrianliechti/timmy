// Package cli provides the timmy commands for use in other Go CLIs.
package cli

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	gocli "github.com/adrianliechti/go-cli"
	"github.com/google/go-containerregistry/pkg/authn"
)

// Command runs the subcommands in the caller's process.
// Its zero value uses the name "timmy" and the process's standard streams.
type Command struct {
	Name    string   // Full invocation shown in help, for example "mytool container".
	Version string   // What the daemon reports as its version, "dev" unless set.
	Stdin   *os.File // A terminal, file, or pipe. Interactive TTY mode requires a terminal.
	Stdout  io.Writer
	Stderr  io.Writer

	keychain authn.Keychain // The registry credentials, in place of Docker's.
}

// Run executes args starting with the subcommand name. It returns an ExitStatus
// when a container exits unsuccessfully. The caller owns signal and exit handling.
func (c Command) Run(ctx context.Context, args []string) error {
	if c.Name == "" {
		c.Name = "timmy"
	}
	if c.Stdin == nil {
		c.Stdin = os.Stdin
	}
	if c.Stdout == nil {
		c.Stdout = os.Stdout
	}
	if c.Stderr == nil {
		c.Stderr = os.Stderr
	}
	return c.app().RunArgs(ctx, args)
}

func (c Command) app() *gocli.Command {
	app := &gocli.Command{
		Name:                  c.Name,
		Usage:                 "Build and run Linux AMD64 and ARM64 images",
		Reader:                c.Stdin,
		Writer:                c.Stdout,
		ErrWriter:             c.Stderr,
		StrictFlagNames:       true,
		EnableShellCompletion: !strings.ContainsAny(c.Name, " \t"),
		Commands: []*gocli.Command{
			c.runCommand(),
			c.composeCommand(),
			c.volumeCommand(),
			c.daemonCommand(),
			c.buildCommand(),
			c.imageCommand(),
			c.registryCommand(),
		},
	}
	setUsage(app, c.Name)
	return app
}

// Keep the Docker-style synopsis, including the full invocation when embedded.
// Aliases in the input still show the canonical command in help.
func setUsage(cmd *gocli.Command, name string) {
	cmd.UsageText = "Usage: " + name
	if len(cmd.Flags) != 0 {
		cmd.UsageText += " [OPTIONS]"
	}
	if len(cmd.Commands) != 0 {
		cmd.UsageText += " COMMAND"
		cmd.StopOnNthArg = new(1)
		cmd.Action = groupHelp
	} else if cmd.ArgsUsage != "" {
		cmd.UsageText += " " + cmd.ArgsUsage
	}
	for _, child := range cmd.Commands {
		setUsage(child, name+" "+child.Name)
	}
}

func groupHelp(_ context.Context, cmd *gocli.Command) error {
	if cmd != cmd.Root() && cmd.NArg() == 0 {
		return gocli.ShowCommandHelp(cmd)
	}

	// A missing top-level command or an unknown command is a usage error.
	// The parent application decides where to print it.
	var out strings.Builder
	if cmd.NArg() != 0 {
		group := ""
		if cmd != cmd.Root() {
			group = cmd.Name + " "
		}
		fmt.Fprintf(&out, "unknown %scommand %q\n", group, cmd.Args().First())
	}
	cmd.Writer = &out
	if err := gocli.ShowCommandHelp(cmd); err != nil {
		return err
	}
	return errors.New(strings.TrimSuffix(out.String(), "\n"))
}

// Docker parses capabilities and build platforms as CSV records. Other
// repeatable options, such as --mount, keep each occurrence intact.
type csvList []string

func (v *csvList) String() string { return strings.Join(*v, ",") }
func (v *csvList) Get() any       { return []string(*v) }

func (v *csvList) Set(s string) error {
	if s == "" {
		if *v == nil {
			*v = csvList{}
		}
		return nil
	}
	fields, err := csv.NewReader(strings.NewReader(s)).Read()
	if err != nil {
		return err
	}
	*v = append(*v, fields...)
	return nil
}
