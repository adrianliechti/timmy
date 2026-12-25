package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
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
		// Parser errors already include the full command name.
		message := err.Error()
		if !strings.HasPrefix(message, "timmy:") && !strings.HasPrefix(message, "timmy ") {
			message = "timmy: " + message
		}
		fmt.Fprintln(os.Stderr, message)
		os.Exit(1)
	}
}
