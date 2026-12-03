package cli

import (
	"strings"
	"testing"
)

type testInv struct{}

func cmd(name string, aliases ...string) *Command[testInv] {
	return &Command[testInv]{Name: name, Aliases: aliases, Group: "G", Summary: "does " + name}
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
		"no summary":            {{Name: "x", Group: "G"}},
		"max below min":         {badArgs},
	} {
		if _, err := NewTable("prog", []string{"G"}, cmds...); err == nil {
			t.Errorf("%s: NewTable accepted it", name)
		} else if !strings.HasPrefix(err.Error(), "prog") {
			t.Errorf("%s: error %q doesn't name the program", name, err)
		}
	}
}
