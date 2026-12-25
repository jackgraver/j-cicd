package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	cli "github.com/jackgraver/j-cli"
	"j-cicd/internal/guide"
)

// guideOpts is `guide`'s flags.
type guideOpts struct {
	Short bool `flag:"short" help:"print only the summary at the top of the guide"`
}

// cmdGuide prints the embedded guide for agents operating j-cicd, followed
// by the command reference generated from the command table. It goes to
// stdout because it's data a caller reads, and needs no terminal.
func cmdGuide(_ context.Context, inv *invocation, o *guideOpts) error {
	text := guide.Text()
	if o.Short {
		text = guide.Short()
	} else {
		ref, err := commandReference()
		if err != nil {
			return err
		}
		text = strings.TrimRight(text, "\n") + "\n\n" + ref
	}
	_, err := fmt.Fprintf(inv.Stdout, "<!-- j-cicd %s -->\n%s", cli.Version(version), text)
	return err
}

// commandReference is the guide's last section: every command with its
// arguments, summary and flags, from the same table that dispatches them,
// so the guide can't describe a flag the binary doesn't have or miss one
// it does.
func commandReference() (string, error) {
	app, err := newApp(io.Discard, io.Discard)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("## Command reference\n\nGenerated from this binary's command table: every command and flag it has.\n")
	for _, group := range app.Table.Groups {
		fmt.Fprintf(&b, "\n### %s\n", group)
		for _, c := range app.Table.Commands {
			if c.Group != group {
				continue
			}
			usage := "j-cicd " + c.Name
			if c.Args != "" {
				usage += " " + c.Args
			}
			fmt.Fprintf(&b, "\n`%s`: %s", usage, c.Summary)
			if len(c.Aliases) > 0 {
				fmt.Fprintf(&b, " (alias `%s`)", strings.Join(c.Aliases, "`, `"))
			}
			b.WriteString("\n")
			flags, err := app.Flags(c)
			if err != nil {
				return "", err
			}
			if len(flags) > 0 {
				b.WriteString("\n")
			}
			for _, f := range flags {
				help := f.Help
				if f.Default != "" {
					help += " (default " + f.Default + ")"
				}
				fmt.Fprintf(&b, "- `%s`: %s\n", f.Synopsis(), help)
			}
		}
	}
	return b.String(), nil
}
