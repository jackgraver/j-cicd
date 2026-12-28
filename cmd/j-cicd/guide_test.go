package main

import (
	"io"
	"regexp"
	"strings"
	"testing"

	cli "github.com/jackgraver/j-cli"
	"j-cicd/internal/guide"
)

// What the guide's prose has to cover: the commands and the flags its
// workflows rely on. Every command and flag also appears in the generated
// command reference (see TestGuideReferenceListsEveryFlag), but a
// workflow nobody wrote down is what this catches.
var guideMustMention = []string{
	"check", "build", "deploy", "merge", "rollback", "add", "remove", "list", "history", "logs", "cancel",
	"init", "ui", "version", "guide",
	"--plan", "-o", "-v", "-q", "--push", "--commit", "--ref", "--deploy", "--method", "--with",
	"--tail", "--stage", "--grep", "--raw", "-f", "-n", "--checks", "--short", "--json",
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

func TestGuideProseMentionsTheWorkflows(t *testing.T) {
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
	if err := guideDoc().Check(); err != nil {
		t.Error(err)
	}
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

// The printed guide ends with a reference generated from the table: every
// command with its arguments and every flag it takes.
func TestGuideReferenceListsEveryFlag(t *testing.T) {
	out, _, err := dispatch(t, "guide")
	if err != nil {
		t.Fatal(err)
	}
	ref := out[strings.Index(out, "## Command reference"):]
	app, err := newApp(io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range app.Table.Commands {
		if !strings.Contains(ref, "`j-cicd "+c.Name) {
			t.Errorf("reference lacks %s", c.Name)
		}
		flags, _ := app.Flags(c)
		for _, f := range flags {
			if !strings.Contains(ref, "- `"+f.Synopsis()+"`: "+f.Help) {
				t.Errorf("reference lacks %s %s", c.Name, f.Synopsis())
			}
		}
	}
	if short, _, _ := dispatch(t, "guide", "--short"); strings.Contains(short, "## Command reference") {
		t.Error("--short includes the reference")
	}
}
