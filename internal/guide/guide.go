// Package guide holds the operating guide for AI agents that use j-cicd.
// It is embedded in the binary so it always matches the installed version.
package guide

import (
	_ "embed"
	"strings"
)

//go:embed agent.md
var text string

// Text returns the guide.
func Text() string { return text }

// shortStart is the heading of the summary at the top of the guide; the
// next heading ends it.
const shortStart = "\n## Short version\n"

// Short returns just the summary at the top of the guide, which covers most
// sessions and points to the rest by topic.
func Short() string {
	start := strings.Index(text, shortStart)
	if start < 0 {
		return text
	}
	if end := strings.Index(text[start+len(shortStart):], "\n## "); end >= 0 {
		return text[:start+len(shortStart)+end+1]
	}
	return text
}
