package main

import (
	"strconv"
	"strings"
)

// hasBoolFlag reports whether args set the boolean flag name. It's for
// args that failed to parse: the flag package stops at the bad flag, so
// one given after it was never set, but the caller still asked for it.
func hasBoolFlag(args []string, want string) bool {
	set := false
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
			set = true
		} else if b, err := strconv.ParseBool(value); err == nil {
			// The flag package accepts any strconv.ParseBool spelling.
			set = b
		}
	}
	// The last one wins, as it does for the flag package.
	return set
}
