package main

import (
	"fmt"
	"os"

	"j-cicd/internal/cli"
	"j-cicd/internal/guide"
)

// cmdGuide prints the embedded guide for agents operating j-cicd. It goes to
// stdout because it's data a caller reads, and needs no terminal.
func cmdGuide(args []string) error {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(os.Stderr, "Usage: j-cicd guide [--short]\n\nPrint the operating guide for AI agents using j-cicd; --short prints only the summary at its top.")
		return nil
	}
	text := guide.Text()
	if len(args) == 1 && args[0] == "--short" {
		text = guide.Short()
	} else if len(args) > 0 {
		return cli.UsageError(fmt.Errorf("guide takes only --short, got %q", args[0]))
	}
	fmt.Printf("<!-- j-cicd %s -->\n%s", cli.Version(version), text)
	return nil
}
