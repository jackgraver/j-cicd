package main

import "strings"

// flagValue is the value args give the string flag name, or "" if they
// don't. It's for args that failed to parse: the flag
// package stops at the bad flag, so one given after it was never set, but
// the caller still asked for it.
func flagValue(args []string, want string) string {
	value := ""
	for i, a := range args {
		flagName, ok := strings.CutPrefix(a, "--")
		if !ok {
			flagName, ok = strings.CutPrefix(a, "-")
		}
		if !ok {
			continue
		}
		name, v, hasValue := strings.Cut(flagName, "=")
		switch {
		case name != want:
		case hasValue:
			value = v
		case i+1 < len(args):
			value = args[i+1]
		}
	}
	// The last one wins, as it does for the flag package.
	return value
}
