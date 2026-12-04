package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
)

// App runs a binary's commands from its Table: it finds the command,
// binds and parses its flags, checks its positionals and options, and
// runs it. Everything about how a command is invoked, rather than what
// it does, lives here, so it's the same for every command.
type App[I any] struct {
	Table *Table[I]
	// Intro and Outro frame the command list in the program's help.
	Intro, Outro string
	// Stdout gets help that was asked for (-h, help); Stderr gets
	// usage mistakes the dispatcher reports itself.
	Stdout, Stderr io.Writer
	// Shared makes the invocation for cmd around call, and returns the
	// structs holding the shared flags cmd takes, for BindFlags to bind
	// next to the command's own options. Nil means no shared flags and
	// a zero invocation.
	Shared func(cmd *Command[I], call *Call) (I, []any)
	// UsageFailed, if set, is told about a usage error caught before the
	// command ran: a bad flag, the wrong number of positionals, a failed
	// Validate. args are the command's raw arguments and parsed says
	// whether its flags parsed (if not, inv's shared flags may be only
	// partly set). j-cicd uses it to print the error as a JSON object
	// when --json was asked for. The error is returned either way.
	UsageFailed func(inv I, args []string, parsed bool, err error)
	// Validate, if set, checks the shared flags once parsed, before the
	// command's own Validate; an error is a usage error like a bad flag.
	Validate func(inv I) error
	// Context makes the context of a command with Interrupt set; nil
	// means signal handling is left to the process defaults.
	Context func() (context.Context, context.CancelFunc)
}

// Dispatch runs the command args name. -h and help print to Stdout and
// return nil. Any other error is the caller's to log (unless it wraps
// ErrShown) and turn into an exit status with ExitCode: a mistake in the
// invocation is an ExitUsage error.
func (a *App[I]) Dispatch(args []string) error {
	t := a.Table
	if len(args) == 0 {
		fmt.Fprint(a.Stderr, a.Help())
		return &ExitError{Code: ExitUsage, Err: ErrShown}
	}
	if isHelpWord(args[0]) {
		if len(args) > 1 {
			if c, ok := t.Lookup(args[1]); ok {
				return a.commandHelp(c)
			}
		}
		fmt.Fprint(a.Stdout, a.Help())
		return nil
	}
	c, ok := t.Lookup(args[0])
	if !ok {
		hint := ""
		if s := t.Suggest(args[0]); s != "" {
			hint = fmt.Sprintf("; did you mean %q?", s)
		}
		return UsageError(fmt.Errorf("unknown command %q%s (run \"%s help\" for the list)", args[0], hint, t.Program))
	}

	_, inv, opts, err := a.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return a.commandHelp(c)
	}
	if err != nil {
		return err
	}
	ctx := context.Background()
	if c.Interrupt && a.Context != nil {
		var stop context.CancelFunc
		ctx, stop = a.Context()
		defer stop()
	}
	return c.run(ctx, inv, opts)
}

// Parse finds the command args names, binds its flags, parses the rest of
// args into them and checks the result: everything Dispatch does short of
// running the command. It returns the invocation and options to run it
// with; flag.ErrHelp means -h was given.
func (a *App[I]) Parse(args []string) (*Command[I], I, any, error) {
	var zero I
	if len(args) == 0 {
		return nil, zero, nil, UsageError(errors.New("no command"))
	}
	c, ok := a.Table.Lookup(args[0])
	if !ok {
		return nil, zero, nil, UsageError(fmt.Errorf("unknown command %q", args[0]))
	}
	inv, opts, err := a.parse(c, args[1:])
	return c, inv, opts, err
}

func (a *App[I]) parse(c *Command[I], args []string) (I, any, error) {
	call := &Call{Program: a.Table.Program, Command: c.Name, Stdout: a.Stdout, Stderr: a.Stderr}
	fs, inv, opts, flags, err := a.bind(c, call)
	if err != nil {
		// A table that can't bind is a bug in the binary, not in how
		// it was invoked, and go test catches it (see BindFlags).
		return inv, nil, err
	}
	fail := func(parsed bool, err error) (I, any, error) {
		if ExitCode(err) == ExitFailure {
			err = UsageError(err)
		}
		if a.UsageFailed != nil {
			a.UsageFailed(inv, args, parsed, err)
		}
		return inv, nil, err
	}

	positional, err := ParseInterleaved(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		return inv, nil, err
	}
	if err != nil {
		return fail(false, fmt.Errorf("%w (run \"%s %s -h\" for usage)", err, a.Table.Program, c.Name))
	}
	if len(positional) < c.MinArgs || len(positional) > c.MaxArgs {
		return fail(true, fmt.Errorf("usage: %s", synopsis(a.Table.Program, c, len(flags) > 0)))
	}
	call.Args = positional

	canonical := map[string]string{}
	for _, f := range flags {
		for _, n := range f.Names {
			canonical[n] = f.Names[0]
		}
	}
	call.set = map[string]bool{}
	fs.Visit(func(f *flag.Flag) { call.set[canonical[f.Name]] = true })

	if a.Validate != nil {
		if err := a.Validate(inv); err != nil {
			return fail(true, err)
		}
	}
	if v, ok := opts.(Validator[I]); ok {
		if err := v.Validate(inv); err != nil {
			// A usage error, unless it already says how to exit.
			return fail(true, err)
		}
	}
	return inv, opts, nil
}

// bind makes c's flag set, its invocation and options, and binds the
// shared flags and then the command's own onto the set.
func (a *App[I]) bind(c *Command[I], call *Call) (*flag.FlagSet, I, any, []Flag, error) {
	var inv I
	var shared []any
	if a.Shared != nil {
		inv, shared = a.Shared(c, call)
	}
	fs := flag.NewFlagSet(c.Name, flag.ContinueOnError)
	opts := c.newOpts()
	var flags []Flag
	// The command's own first: help lists what's particular to it
	// before what every similar command takes.
	for _, o := range append([]any{opts}, shared...) {
		f, err := BindFlags(fs, o)
		if err != nil {
			return nil, inv, nil, nil, fmt.Errorf("%s %s: %w", a.Table.Program, c.Name, err)
		}
		flags = append(flags, f...)
	}
	return fs, inv, opts, flags, nil
}

// Flags are the flags c takes, its own and the shared ones, as help
// lists them. An error means the command's options can't be bound.
func (a *App[I]) Flags(c *Command[I]) ([]Flag, error) {
	_, _, _, flags, err := a.bind(c, &Call{Program: a.Table.Program, Command: c.Name, Stdout: io.Discard, Stderr: io.Discard})
	return flags, err
}

func (a *App[I]) commandHelp(c *Command[I]) error {
	text, err := a.CommandHelp(c)
	if err != nil {
		return err
	}
	fmt.Fprint(a.Stdout, text)
	return nil
}

// ErrShown marks an error whose message the dispatcher already printed:
// the binary should exit with its code without logging it again.
var ErrShown = errors.New("usage shown")
