package cli

import (
	"context"
	"fmt"
	"io"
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
	// and MaxArgs bound how many positionals it accepts (MaxArgs
	// Unlimited for no bound).
	Args             string
	MinArgs, MaxArgs int
	// Shared says which of the binary's common flags the command takes,
	// as a bit set whose meaning belongs to the binary (App.Shared).
	Shared uint
	// Interrupt makes Ctrl-C / SIGTERM cancel the command's context
	// (App.Context) instead of killing the process outright.
	Interrupt bool

	// newOpts returns a fresh copy of the command's options, preset to
	// their defaults, and run runs the command with them. NewCommand
	// fills both in, erasing the options' type so one Table holds
	// commands whose options differ.
	newOpts func() any
	run     func(ctx context.Context, inv I, opts any) error
}

// NewCommand completes c with its options and the function that runs it.
// defaults is the options as they are before any flag is parsed: each
// tagged field's value is that flag's default (see BindFlags). run stays
// typed: it gets *O, not an any to assert on.
//
// If *O has a Validate(I) error method (see Validator), it runs after
// parsing and before run, and an error from it is a usage error the
// dispatcher reports like a bad flag.
func NewCommand[I, O any](c Command[I], defaults O, run func(ctx context.Context, inv I, opts *O) error) *Command[I] {
	c.newOpts = func() any {
		o := defaults
		return &o
	}
	c.run = func(ctx context.Context, inv I, opts any) error { return run(ctx, inv, opts.(*O)) }
	return &c
}

// Validator is implemented by options that need checking once parsed:
// combinations of flags, the shape of a positional, anything a flag's
// type can't say. It gets the whole invocation, shared flags included,
// and may fill in untagged fields of the options from what it checked.
type Validator[I any] interface {
	Validate(inv I) error
}

// Call is what the dispatcher knows about one invocation. A binary's
// invocation type embeds it and adds what that binary's commands share.
type Call struct {
	// Program and Command name what ran ("j-cicd", "run"); Command is
	// the canonical name even if an alias was typed.
	Program, Command string
	// Args are the positional arguments, flags removed.
	Args []string
	// Stdout carries data and Stderr prose, so a test can check exactly
	// what went where.
	Stdout, Stderr io.Writer
	// set holds the canonical names of the flags given explicitly.
	set map[string]bool
}

// IsSet reports whether the flag named name (its canonical name, the
// first in its tag) was given, as opposed to left at its default.
func (c *Call) IsSet(name string) bool { return c.set[name] }

// Unlimited is MaxArgs for a command taking any number of positionals.
const Unlimited = int(^uint(0) >> 1)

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
		if c.run == nil {
			return nil, fmt.Errorf("%s: command %q wasn't made with NewCommand", program, c.Name)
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
