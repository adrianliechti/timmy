package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/adrianliechti/timmy/cli"
)

// The release build sets the version.
var version = "dev"

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println("timmy version", version)
		return
	}
	// A closed terminal sends SIGHUP: the cluster and the daemon still
	// restore the contexts that they selected.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	// The first signal asks the command to end, which for the services of a
	// project means stopping them. A second one ends the process at once.
	context.AfterFunc(ctx, stop)
	err := (cli.Command{Version: version}).Run(ctx, os.Args[1:])
	interrupted := ctx.Err() != nil
	stop()
	if err != nil {
		var status cli.ExitStatus
		if errors.As(err, &status) {
			os.Exit(status.ExitCode())
		}
		if interrupted && errors.Is(err, context.Canceled) {
			os.Exit(130)
		}
		fmt.Fprintln(os.Stderr, "timmy:", err)
		os.Exit(1)
	}
}
