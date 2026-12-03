package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"os"

	"j-cicd/internal/cli"
)

// appStart dispatches args to a subcommand and returns the exit code. It
// is the only place the agent decides how the process exits.
func appStart(args []string) int {
	if len(args) == 0 {
		printUsage()
		return cli.ExitUsage
	}

	var err error
	switch args[0] {
	case "deploy":
		err = cmdDeploy(args[1:])
	case "rollback":
		err = cmdRollback(args[1:])
	case "status":
		err = cmdStatus(args[1:])
	case "version":
		fmt.Println("j-cicd-agent", cli.Version(version))
	case "help", "-h", "--help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", args[0])
		printUsage()
		return cli.ExitUsage
	}

	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return cli.ExitOK
		}
		log.Printf("%v", err)
		return cli.ExitCode(err)
	}
	return cli.ExitOK
}
