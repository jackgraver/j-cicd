package main

import (
	"regexp"
	"strings"
	"testing"

	"j-cicd/internal/cli"
	"j-cicd/internal/guide"
)

// subcommands and flags every agent needs to know about. If one is added to
// the CLI without being listed here and in the guide, the guide has drifted.
var guideMustMention = []string{
	"run", "rollback", "add", "remove", "list", "history", "logs", "cancel",
	"init", "ui", "version", "guide",
	"--plan", "--json", "--no-push", "--no-deploy", "--deploy-dirty", "-v", "--quiet", "--tail",
	"--stage", "--grep", "--raw", "--commit", "--brief", "--short", "--ref", "--last", "--limit", "--checks", "deploy", "check", "merge", "--method", "--deploy",
}

// mentioned reports whether the guide names w as a command or flag: as a
// whitespace-separated word inside a backtick code span, so "list" doesn't
// match inside "lists" or "ui" inside "guide".
func mentioned(g, w string) bool {
	for _, span := range regexp.MustCompile("`([^`]+)`").FindAllStringSubmatch(g, -1) {
		for _, tok := range strings.Fields(span[1]) {
			if tok == w || strings.HasPrefix(tok, w+"=") {
				return true
			}
		}
	}
	return false
}

func TestGuideMentionsEverything(t *testing.T) {
	g := guide.Text()
	for _, w := range guideMustMention {
		if !mentioned(g, w) {
			t.Errorf("guide doesn't mention %q as a command or flag in backticks", w)
		}
	}
}

func TestMentionedIsWholeWord(t *testing.T) {
	g := "lists runs, a guide to build the version. `run --plan` and `logs <n> -f`."
	for _, w := range []string{"list", "ui", "version", "-v"} {
		if mentioned(g, w) {
			t.Errorf("%q matched inside prose", w)
		}
	}
	for _, w := range []string{"run", "--plan", "logs", "-f"} {
		if !mentioned(g, w) {
			t.Errorf("%q should match", w)
		}
	}
}

// Every command in the table must appear in the guide, so adding a
// command without documenting it fails here.
func TestGuideCoversEveryCommand(t *testing.T) {
	g := guide.Text()
	for _, c := range commands() {
		if !mentioned(g, c.Name) {
			t.Errorf("the table has %q but the guide doesn't mention it", c.Name)
		}
	}
}

func TestGuideCommand(t *testing.T) {
	out, _, err := dispatch(t, "guide")
	if err != nil || !strings.Contains(out, "## Short version") {
		t.Fatalf("guide: %v\n%s", err, out)
	}
	if out, _, err := dispatch(t, "guide", "-h"); err != nil || !strings.Contains(out, "--short") {
		t.Fatalf("-h should print help, got %v:\n%s", err, out)
	}
	if _, _, err := dispatch(t, "guide", "x"); cli.ExitCode(err) != cli.ExitUsage {
		t.Fatalf("want usage error for extra argument, got %v", err)
	}
}
