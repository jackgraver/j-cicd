package main

import (
	"context"
	"fmt"

	"j-cicd/internal/cli"
	"j-cicd/internal/guide"
)

// guideOpts is `guide`'s flags.
type guideOpts struct {
	Short bool `flag:"short" help:"print only the summary at the top of the guide"`
}

// cmdGuide prints the embedded guide for agents operating j-cicd. It goes to
// stdout because it's data a caller reads, and needs no terminal.
func cmdGuide(_ context.Context, inv *invocation, o *guideOpts) error {
	text := guide.Text()
	if o.Short {
		text = guide.Short()
	}
	_, err := fmt.Fprintf(inv.Stdout, "<!-- j-cicd %s -->\n%s", cli.Version(version), text)
	return err
}
