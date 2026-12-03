package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"os"

	"j-cicd/internal/cli"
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
	if len(args) == 0 {
		// Bare `j-cicd` at a terminal is "show me my projects"; from a
		// script it's a mistake worth a usage error, not a UI.
		if isTerminal(os.Stdin) && isTerminal(os.Stdout) {
			args = []string{"ui"}
		} else {
			printUsage()
			return cli.ExitUsage
		}
	}

	var err error
	switch args[0] {
	case "ui":
		err = cmdUI(args[1:])
	case "run":
		err = cmdRun(args[1:])
	case "deploy":
		err = cmdDeploy(args[1:])
	case "check":
		err = cmdCheck(args[1:])
	case "merge":
		err = cmdMerge(args[1:])
	case "rollback":
		err = cmdRollback(args[1:])
	case "add":
		err = cmdAdd(args[1:])
	case "remove", "rm":
		err = cmdRemove(args[1:])
	case "list", "ls":
		err = cmdList(args[1:])
	case "history":
		err = cmdHistory(args[1:])
	case "logs":
		err = cmdLogs(args[1:])
	case "cancel":
		err = cmdCancel(args[1:])
	case "init":
		err = cmdInit(args[1:])
	case "guide":
		err = cmdGuide(args[1:])
	case "version":
		fmt.Println("j-cicd", cli.Version(version))
	case "help", "-h", "--help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", args[0])
		printUsage()
		return cli.ExitUsage
	}

	if err != nil {
		// -h on a subcommand already printed its usage.
		if errors.Is(err, flag.ErrHelp) {
			return cli.ExitOK
		}
		log.Printf("%v", err)
		return cli.ExitCode(err)
	}
	return cli.ExitOK
}
