// Package runlog is the format of a run's output.log: the stage markers
// written as each stage starts, cleaning a line of command output into
// plain text, and the filters `j-cicd logs` applies when reading it back.
package runlog

import (
	"fmt"
	"io"
)

// markerPrefix starts the line that marks a stage's start in the run log:
// "== stage <kind> <name> ==", e.g. "== stage step test ==" or
// "== stage build app ==".
const markerPrefix = "== stage "

// StageText is what follows the marker prefix for a stage: "<kind> <name>",
// or just the kind for a stage that has no name of its own (name == kind).
// It is also the unambiguous form `logs --stage` accepts.
func StageText(kind, name string) string {
	if name == kind || name == "" {
		return kind
	}
	return kind + " " + name
}

// WriteStageMarker writes the line that marks the start of a stage.
func WriteStageMarker(w io.Writer, kind, name string) {
	fmt.Fprintf(w, "%s%s ==\n", markerPrefix, StageText(kind, name))
}
