package cli

import (
	"fmt"
	"strings"
)

// Help is the program's help: Intro, the commands grouped in the table's
// order, then Outro. It's generated from the table, so a command can't be
// missing from it.
func (a *App[I]) Help() string {
	t := a.Table
	var b strings.Builder
	if a.Intro != "" {
		b.WriteString(strings.TrimRight(a.Intro, "\n") + "\n\n")
	}
	fmt.Fprintf(&b, "Usage: %s <command> [arguments] [flags]\n", t.Program)

	// One column width for every group, so the summaries line up; a
	// command too long for it gets its summary on the next line rather
	// than pushing every other one across the screen.
	width := 0
	for _, c := range t.Commands {
		if n := len(commandColumn(c)); n <= maxColumn {
			width = max(width, n)
		}
	}
	for _, g := range t.Groups {
		var lines []string
		for _, c := range t.Commands {
			if c.Group != g {
				continue
			}
			if col := commandColumn(c); len(col) > width {
				lines = append(lines, "  "+col, fmt.Sprintf("  %-*s  %s", width, "", c.Summary))
			} else {
				lines = append(lines, fmt.Sprintf("  %-*s  %s", width, col, c.Summary))
			}
		}
		if len(lines) > 0 {
			fmt.Fprintf(&b, "\n%s:\n%s\n", g, strings.Join(lines, "\n"))
		}
	}
	if a.Outro != "" {
		b.WriteString("\n" + strings.TrimRight(a.Outro, "\n") + "\n")
	}
	fmt.Fprintf(&b, "\nRun \"%s <command> -h\" (or \"%s help <command>\") for a command's flags.\n", t.Program, t.Program)
	return b.String()
}

// maxColumn is the widest the command column of the program's help gets.
const maxColumn = 28

// commandColumn is a command as the program's help lists it: its names
// and positionals, "remove, rm <name>".
func commandColumn[I any](c *Command[I]) string {
	s := strings.Join(c.names(), ", ")
	if c.Args != "" {
		s += " " + c.Args
	}
	return s
}

// CommandHelp is c's help: its usage line, summary, aliases and every
// flag it takes with its description and default.
func (a *App[I]) CommandHelp(c *Command[I]) (string, error) {
	flags, err := a.Flags(c)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Usage: %s\n\n%s\n", synopsis(a.Table.Program, c, len(flags) > 0), c.Summary)
	if len(c.Aliases) > 0 {
		fmt.Fprintf(&b, "\nAliases: %s\n", strings.Join(c.Aliases, ", "))
	}
	if len(flags) > 0 {
		b.WriteString("\nFlags:\n")
		for _, f := range flags {
			help := f.Help
			if f.Default != "" {
				help += " (default " + f.Default + ")"
			}
			fmt.Fprintf(&b, "  %s\n        %s\n", f.Synopsis(), help)
		}
	}
	return b.String(), nil
}

// synopsis is c's usage line: "j-cicd logs <run-id|name|dir> [flags]".
func synopsis[I any](program string, c *Command[I], hasFlags bool) string {
	s := program + " " + c.Name
	if c.Args != "" {
		s += " " + c.Args
	}
	if hasFlags {
		s += " [flags]"
	}
	return s
}

// Suggest is the command name closest to a mistyped one, for "did you
// mean": the only command name it's a prefix of ("hist"), else the
// nearest name or alias within two edits, a swap of neighbours counting as
// one ("rnu"). "" if nothing is close.
func (t *Table[I]) Suggest(typed string) string {
	if typed == "" {
		return ""
	}
	var prefixed []string
	for _, c := range t.Commands {
		if strings.HasPrefix(c.Name, typed) {
			prefixed = append(prefixed, c.Name)
		}
	}
	if len(prefixed) == 1 {
		return prefixed[0]
	}
	best, bestDist := "", 3
	for _, c := range t.Commands {
		for _, n := range c.names() {
			// Below len(typed): two edits turn any two-letter word
			// into any other.
			if d := editDistance(typed, n); d < bestDist && d < len(typed) {
				best, bestDist = c.Name, d
			}
		}
	}
	return best
}

// editDistance is the optimal string alignment distance between a and b:
// insertions, deletions, substitutions and swaps of adjacent characters,
// which is how command names usually get mistyped ("rnu").
func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	d := make([][]int, len(ra)+1)
	for i := range d {
		d[i] = make([]int, len(rb)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(ra); i++ {
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(ra)][len(rb)]
}
