package main

import (
	"errors"
	"log"
	"os"

	"j-cicd/internal/cli"
)

// appStart dispatches args to a subcommand and returns the exit code. It
// is the only place the agent decides how the process exits.
func appStart(args []string) int {
	app, err := newApp(os.Stdout, os.Stderr)
	if err == nil {
		err = app.Dispatch(args)
	}
	if err != nil && !errors.Is(err, cli.ErrShown) {
		log.Printf("%v", err)
	}
	return cli.ExitCode(err)
}
