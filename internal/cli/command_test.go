package cli

import (
	"context"
	"strings"
	"testing"
)

type testInv struct{}

type noOpts struct{}

func cmd(name string, aliases ...string) *Command[testInv] {
	return NewCommand(Command[testInv]{Name: name, Aliases: aliases, Group: "G", Summary: "does " + name}, noOpts{},
		func(context.Context, testInv, *noOpts) error { return nil })
}

func TestNewTableIndexesNamesAndAliases(t *testing.T) {
	tab, err := NewTable("prog", []string{"G"}, cmd("list", "ls"), cmd("run"))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"list": "list", "ls": "list", "run": "run"} {
		if c, ok := tab.Lookup(name); !ok || c.Name != want {
			t.Errorf("Lookup(%q) = %v, %v; want %s", name, c, ok, want)
		}
	}
	if _, ok := tab.Lookup("nope"); ok {
		t.Error("found a command that isn't there")
	}
	if tab.Commands[0].Name != "list" || tab.Commands[1].Name != "run" {
		t.Error("the table must keep the order it was given")
	}
}

func TestNewTableRejectsBadTables(t *testing.T) {
	noGroup := cmd("x")
	noGroup.Group = "Other"
	badArgs := cmd("x")
	badArgs.MinArgs = 2
	for name, cmds := range map[string][]*Command[testInv]{
		"duplicate name":        {cmd("run"), cmd("run")},
		"alias names a command": {cmd("list", "ls"), cmd("ls")},
		"duplicate alias":       {cmd("list", "ls"), cmd("lsx", "ls")},
		"reserved help":         {cmd("x", "help")},
		"unknown group":         {noGroup},
		"no summary":            {NewCommand(Command[testInv]{Name: "x", Group: "G"}, noOpts{}, func(context.Context, testInv, *noOpts) error { return nil })},
		"not from NewCommand":   {{Name: "x", Group: "G", Summary: "s"}},
		"max below min":         {badArgs},
	} {
		if _, err := NewTable("prog", []string{"G"}, cmds...); err == nil {
			t.Errorf("%s: NewTable accepted it", name)
		} else if !strings.HasPrefix(err.Error(), "prog") {
			t.Errorf("%s: error %q doesn't name the program", name, err)
		}
	}
}

func TestNewCommandGivesEachRunFreshDefaults(t *testing.T) {
	type opts struct{ N int }
	var seen []int
	c := NewCommand(Command[testInv]{Name: "x"}, opts{N: 20}, func(_ context.Context, _ testInv, o *opts) error {
		seen = append(seen, o.N)
		o.N = 99
		return nil
	})
	for range 2 {
		if err := c.run(context.Background(), testInv{}, c.newOpts()); err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 2 || seen[0] != 20 || seen[1] != 20 {
		t.Errorf("runs saw %v, want the default 20 both times", seen)
	}
}
