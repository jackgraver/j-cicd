// Package report is how j-cicd describes runs and errors to scripts and
// agents: the --json objects (whose schema is the tool's public API), the
// --brief line, and the commands suggested as next steps after a failure.
package report

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	cli "github.com/jackgraver/j-cli"
	"j-cicd/internal/config"
	"j-cicd/internal/manager"
	"j-cicd/internal/runlog"
	"j-cicd/internal/store"
)

// Run is a run as --json prints it: the stored record plus its
// duration, which isn't stored.
type Run struct {
	store.Run
	DurationSeconds float64 `json:"duration_seconds"`
}

// RunOf is r as --json prints it.
func RunOf(r store.Run) Run {
	return Run{Run: r, DurationSeconds: r.Duration().Round(100 * 1e6).Seconds()}
}

// RunsOf is runs as --json prints them.
func RunsOf(runs []store.Run) []Run {
	out := make([]Run, len(runs))
	for i, r := range runs {
		out[i] = RunOf(r)
	}
	return out
}

// Result is what `run` and `rollback` print: the run, the exit status
// this invocation is returning, and, for a run that didn't succeed,
// commands that would help (next).
type Result struct {
	Run
	ExitCode int      `json:"exit_code"`
	Next     []string `json:"next,omitempty"`
}

// ResultOf is the result of run r, for an invocation exiting with exitCode.
func ResultOf(r store.Run, exitCode int) Result {
	return Result{Run: RunOf(r), ExitCode: exitCode, Next: NextSteps(r)}
}

// Error kinds of Error.
const (
	errKindUsage    = "usage"
	errKindConfig   = "config"
	errKindNotFound = "not_found"
	errKindBusy     = "busy"
	errKindInternal = "internal"
	// errKindRefused is a run j-cicd would not start (a dirty tree, no
	// per-commit tag): fix what the message names, don't report a bug.
	errKindRefused = "refused"
)

// Error is what a command prints under --json when no run was
// recorded, so there is always exactly one object to parse.
type Error struct {
	Status    string   `json:"status"` // always "error"
	ErrorKind string   `json:"error_kind"`
	Error     string   `json:"error"`
	ExitCode  int      `json:"exit_code"`
	Next      []string `json:"next,omitempty"`
}

// ErrNoProject is a run argument that is neither a registered project nor
// a directory.
var ErrNoProject = errors.New("no registered project or directory named")

// ErrorOf classifies err, which makes the command exit with exitCode, for
// --json. project, if known, is used in the suggested next commands.
func ErrorOf(err error, exitCode int, project string) Error {
	e := Error{Status: "error", ErrorKind: errKindInternal, Error: err.Error(), ExitCode: exitCode}
	var configErr *manager.ConfigError
	switch {
	case errors.Is(err, manager.ErrBusy):
		e.ErrorKind = errKindBusy
		if project != "" {
			e.Next = []string{"j-cicd logs " + project + " -f", "j-cicd cancel " + project}
		}
	case errors.Is(err, manager.ErrRefused):
		e.ErrorKind = errKindRefused
		if project != "" {
			e.Next = []string{"j-cicd deploy " + project + " --plan"}
		}
	case errors.Is(err, ErrNoProject):
		e.ErrorKind = errKindNotFound
		e.Next = []string{"j-cicd list"}
	case errors.As(err, &configErr) || e.ExitCode == cli.ExitConfig:
		e.ErrorKind = errKindConfig
	case e.ExitCode == cli.ExitUsage:
		e.ErrorKind = errKindUsage
	}
	return e
}

// BriefLine is --brief's whole output for a run that succeeded:
//
//	ok simple-track 7b2eed0ec256 deployed verified 43s (2 reused)
//
// The words after the revision say what the run did; the count at the
// end, the steps that didn't run because an earlier pass was reused.
func BriefLine(r store.Run) string {
	rev := r.Revision
	if rev == "" {
		rev = "-"
	}
	words := []string{"ok", r.Project, rev}
	switch {
	case r.Kind == store.KindRollback:
		words = append(words, "rolled-back")
	case r.Kind == store.KindCheck:
		words = append(words, "checked")
	case r.Kind == store.KindMerge && r.PR != nil:
		words = append(words, fmt.Sprintf("merged #%d %s", r.PR.Number, shortSHA(r.PR.MergeCommit)))
	case r.Deployed:
		words = append(words, "deployed")
	case len(r.Images) > 0:
		words = append(words, "pushed")
	case len(r.Artifacts) > 0:
		words = append(words, "hashed")
	default:
		words = append(words, "built")
	}
	if len(r.Verified) > 0 {
		words = append(words, "verified")
	}
	words = append(words, fmt.Sprintf("%.0fs", r.Duration().Seconds()))
	if n := reusedSteps(r); n > 0 {
		words = append(words, fmt.Sprintf("(%d reused)", n))
	}
	return strings.Join(words, " ")
}

func reusedSteps(r store.Run) int {
	n := 0
	for _, s := range r.Stages {
		if s.ReusedFrom != "" {
			n++
		}
	}
	return n
}

// BriefFailure is --brief's output for a run that didn't succeed: only
// what is needed to act on the failure, not the stages that passed.
type BriefFailure struct {
	Status   string            `json:"status"`
	ID       string            `json:"id"`
	Project  string            `json:"project"`
	Revision string            `json:"revision,omitempty"`
	Deployed bool              `json:"deployed,omitempty"`
	Failure  *store.RunFailure `json:"failure,omitempty"`
	ExitCode int               `json:"exit_code"`
	Next     []string          `json:"next,omitempty"`
}

// BriefFailureOf is --brief's output for run r, which didn't succeed.
func BriefFailureOf(r store.Run, exitCode int) BriefFailure {
	return BriefFailure{Status: string(r.Status), ID: r.ID, Project: r.Project, Revision: r.Revision,
		Deployed: r.Deployed, Failure: r.Failure, ExitCode: exitCode, Next: NextSteps(r)}
}

// NextSteps are commands worth running after a run that didn't succeed.
func NextSteps(r store.Run) []string {
	if r.Status == store.StatusSuccess || r.ID == "" {
		return nil
	}
	var next []string
	if text := failedStageText(r); text != "" {
		next = append(next, fmt.Sprintf("j-cicd logs %s --stage %s", r.ID, ShellQuote(text)))
	}
	next = append(next, fmt.Sprintf("j-cicd logs %s --tail 200", r.ID))
	if r.Deployed && r.Kind != store.KindRollback {
		next = append(next, "j-cicd rollback "+r.Project)
	}
	if r.Failure != nil {
		next = append(next, agentNext(r)...)
	}
	if r.Failure != nil && r.Failure.Kind == store.FailureConfig {
		next = append(next, "j-cicd build "+r.Project+" --plan")
	}
	return next
}

// agentNext are the next steps for a deploy or rollback the agent didn't
// complete: what to look at when production may not be on the release
// it should be.
func agentNext(r store.Run) []string {
	status := ""
	if a := r.Agent; a != nil {
		status = agentStatus(a.Host, a.Project)
	} else if r.DeployHost != "" {
		status = agentStatus(r.DeployHost, r.Project)
	}
	var next []string
	switch r.Failure.Kind {
	case store.FailureRollbackFailed:
		// Production needs attention: see what runs, then retry the
		// revert (the agent tries it once more on an explicit request).
		if status != "" {
			next = append(next, status)
		}
		if r.Kind != store.KindRollback {
			next = append(next, "j-cicd rollback "+r.Project)
		}
	case store.FailureDeployOutcomeUnknown, store.FailureDeployUncommitted:
		if status != "" {
			next = append(next, status)
		}
	}
	return next
}

// agentStatus is the command that shows the agent's view of a project.
func agentStatus(host, project string) string {
	if host == "" || project == "" || host == config.CommandTarget {
		return ""
	}
	if host == "local" {
		return "j-cicd-agent status " + ShellQuote(project)
	}
	return "ssh " + ShellQuote(host) + " j-cicd-agent status " + ShellQuote(project)
}

// failedStageText is how the log marks the stage that failed ("step test"),
// the unambiguous form for --stage, or "" if no stage failed. A cancelled
// failure has no stage kind of its own, so the kind comes from the stage
// record.
func failedStageText(r store.Run) string {
	f := r.Failure
	if f == nil || f.Stage == "" || f.Kind == store.FailureConfig {
		return ""
	}
	for i := len(r.Stages) - 1; i >= 0; i-- {
		if s := r.Stages[i]; s.Name == f.Stage && s.Status == "failed" {
			return runlog.StageText(s.Kind, s.Name)
		}
	}
	return f.Stage
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_./:@%+=,-]+$`)

// ShellQuote quotes s for a POSIX shell if it needs it.
func ShellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shortSHA is a commit's 12-character form, or "-" for none.
func shortSHA(sha string) string {
	switch {
	case sha == "":
		return "-"
	case len(sha) > 12:
		return sha[:12]
	}
	return sha
}
