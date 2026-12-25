package main

import (
	"errors"
	"log"
	"os"

	cli "github.com/jackgraver/j-cli"
)

// appStart handles application bootstrap: it dispatches args into the
// right subcommand and returns the process exit code. All of j-cicd's
// os.Exit happens at this one boundary.
func appStart(args []string) int {
	// Off a terminal the output is read by a program or an agent, which
	// gets nothing from a timestamp on every line.
	if !isTerminal(os.Stderr) {
		log.SetFlags(0)
	}
	// Bare `j-cicd` at a terminal is "show me my projects"; from a
	// script it's a mistake worth a usage error (the dispatcher's), not
	// a UI.
	if len(args) == 0 && isTerminal(os.Stdin) && isTerminal(os.Stdout) {
		args = []string{"ui"}
	}

	app, err := newApp(os.Stdout, os.Stderr)
	if err == nil {
		err = app.Dispatch(args)
	}
	if err != nil && !errors.Is(err, cli.ErrShown) {
		log.Printf("%v", err)
	}
	return cli.ExitCode(err)
}
