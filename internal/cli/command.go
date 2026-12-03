package cli

import (
	"fmt"
	"slices"
)

// Command describes one subcommand: what it's called, where it sits in
// the help and what it takes. Each binary lists its commands in a Table,
// which is the only place a command has to be added.
//
// I is the binary's invocation type, what every command of that binary
// receives besides its own options (see App).
type Command[I any] struct {
	// Name is what the user types; Aliases are other spellings of it.
	Name    string
	Aliases []string
	// Group is the help section the command is listed under.
	Group string
	// Summary is one line for the command list and the top of its help.
	Summary string
	// Args is the positional synopsis ("[name|dir] <pr>"), and MinArgs
	// and MaxArgs bound how many positionals it accepts.
	Args             string
	MinArgs, MaxArgs int
	// Shared says which of the binary's common flags the command takes,
	// as a bit set whose meaning belongs to the binary (App.Shared).
	Shared uint
	// Interrupt makes Ctrl-C / SIGTERM cancel the command's context
	// (App.Context) instead of killing the process outright.
	Interrupt bool
}

// names is the command's name followed by its aliases.
func (c *Command[I]) names() []string { return append([]string{c.Name}, c.Aliases...) }

// Table is a binary's commands. The slice is the source of truth and
// keeps the order help lists them in (Go randomises map iteration); the
// index, built from it, finds a command by name or alias.
type Table[I any] struct {
	// Program is the binary's name, as usage lines spell it.
	Program string
	// Groups orders the help's sections; every command's Group must be
	// one of them.
	Groups   []string
	Commands []*Command[I]
	index    map[string]*Command[I]
}

// NewTable indexes commands, refusing a name or alias used twice, a
// command without a name or summary, and a group help wouldn't list.
func NewTable[I any](program string, groups []string, commands ...*Command[I]) (*Table[I], error) {
	t := &Table[I]{Program: program, Groups: groups, Commands: commands, index: map[string]*Command[I]{}}
	for _, c := range commands {
		if c.Name == "" || c.Summary == "" {
			return nil, fmt.Errorf("%s: command %q needs a name and a summary", program, c.Name)
		}
		if !slices.Contains(groups, c.Group) {
			return nil, fmt.Errorf("%s %s: group %q is not one of %q", program, c.Name, c.Group, groups)
		}
		if c.MaxArgs < c.MinArgs {
			return nil, fmt.Errorf("%s %s: MaxArgs %d < MinArgs %d", program, c.Name, c.MaxArgs, c.MinArgs)
		}
		for _, n := range c.names() {
			if other, dup := t.index[n]; dup {
				return nil, fmt.Errorf("%s: %q names both %s and %s", program, n, other.Name, c.Name)
			}
			if isHelpWord(n) {
				return nil, fmt.Errorf("%s: %q is reserved for help", program, n)
			}
			t.index[n] = c
		}
	}
	return t, nil
}

// Lookup finds a command by its name or an alias.
func (t *Table[I]) Lookup(name string) (*Command[I], bool) {
	c, ok := t.index[name]
	return c, ok
}

// isHelpWord reports whether a first argument asks for the program's
// help rather than naming a command.
func isHelpWord(s string) bool { return s == "help" || s == "-h" || s == "--help" }
