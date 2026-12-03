package main

import (
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"

	"j-cicd/internal/report"
)

// printJSON writes v to stdout as one line of JSON. Stdout carries only
// data and stderr only prose, so a script can parse the first without
// filtering the second.
func printJSON(v any) error {
	return json.NewEncoder(os.Stdout).Encode(v)
}

// exitCodeOf is the status appStart returns for err.
func exitCodeOf(err error) int {
	if err == nil {
		return exitOK
	}
	var exit *exitError
	if errors.As(err, &exit) {
		return exit.code
	}
	return exitFailure
}

// jsonFail prints err as a --json error object (if asJSON) and returns it,
// for failures before a run is recorded.
func jsonFail(err error, project string, asJSON bool) error {
	if err != nil && asJSON {
		_ = printJSON(report.ErrorOf(err, exitCodeOf(err), project))
	}
	return err
}

// hasJSONFlag reports whether args ask for --json, for errors raised while
// parsing the args themselves.
func hasJSONFlag(args []string) bool { return hasBoolFlag(args, "json") }

// hasBoolFlag reports whether args set the boolean flag name.
func hasBoolFlag(args []string, want string) bool {
	asJSON := false
	for _, a := range args {
		flagName, ok := strings.CutPrefix(a, "--")
		if !ok {
			flagName, ok = strings.CutPrefix(a, "-")
		}
		if !ok {
			continue
		}
		name, value, hasValue := strings.Cut(flagName, "=")
		if name != want {
			continue
		}
		if !hasValue {
			asJSON = true
		} else if b, err := strconv.ParseBool(value); err == nil {
			// The flag package accepts any strconv.ParseBool spelling.
			asJSON = b
		}
	}
	// The last one wins, as it does for the flag package.
	return asJSON
}
