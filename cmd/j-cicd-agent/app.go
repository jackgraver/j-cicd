package main

import (
	"errors"
	"log"
	"os"

	cli "github.com/jackgraver/j-cli"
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
