// Package protocol is everything that crosses the wire between j-cicd on
// the build host and j-cicd-agent where a project deploys: refs, the
// request manifest and the bundle it travels in, the Result the agent
// writes back, and the Hello of the version handshake. Both binaries
// import it, so neither formats or parses any of it by hand.
//
// See docs/adr/0001-deploy-state-machine.md, section 5.
package protocol

import "fmt"

// Version is the protocol this build speaks. The implicit protocol before
// it (refs and flags on the ssh command line, prose and an exit status
// back) counts as 1.
const Version = 2

// Kind is what a project deploys.
type Kind string

const (
	KindImages Kind = "images"
	KindFiles  Kind = "files"
)

// Operation is what a request asks the agent to do.
type Operation string

const (
	OpDeploy   Operation = "deploy"
	OpRollback Operation = "rollback"
	// OpRecover resolves an interrupted operation and nothing else (the
	// agent's own `recover`; never sent by j-cicd).
	OpRecover Operation = "recover"
)

// Phase is how far an operation got: the phases of the agent's journal
// (ADR 0001, section 2). Each is persisted before the step that follows
// it starts.
type Phase string

const (
	PhaseReceived       Phase = "received"
	PhaseStaged         Phase = "staged"
	PhasePreDeployed    Phase = "pre_deployed"
	PhaseApplying       Phase = "applying"
	PhaseHealthy        Phase = "healthy"
	PhaseRollingBack    Phase = "rolling_back"
	PhaseRollbackFailed Phase = "rollback_failed"
)

// Outcome is how an operation ended: the write that closes its journal.
type Outcome string

const (
	// OutcomeCommitted: the new release passed and is recorded as current.
	OutcomeCommitted Outcome = "committed"
	// OutcomeNothingToDo: everything requested was already running.
	OutcomeNothingToDo Outcome = "nothing_to_do"
	// OutcomeAborted: stopped before anything live changed.
	OutcomeAborted Outcome = "aborted"
	// OutcomeRolledBack: the new release failed and the previous one is
	// running again.
	OutcomeRolledBack Outcome = "rolled_back"
	// OutcomeFailedInPlace: the new release failed and there was nothing
	// to roll back to (a first deploy), so it was left running.
	OutcomeFailedInPlace Outcome = "failed_in_place"
	// OutcomeRollbackFailed: the new release failed and so did the
	// rollback; production needs a human.
	OutcomeRollbackFailed Outcome = "rollback_failed"
	// OutcomeUncommitted: the new release passed but recording it failed
	// (ADR crash point C9). It is running; the next invocation commits it.
	OutcomeUncommitted Outcome = "uncommitted"
	// OutcomeRefused: the request was refused before the agent took the
	// project's lock (bad request, unknown project, protocol mismatch).
	OutcomeRefused Outcome = "refused"
	// OutcomeSuperseded is only reported in Result.Recovered: an open
	// rollback_failed journal that this operation replaced.
	OutcomeSuperseded Outcome = "superseded"
)

// Succeeded reports whether o is a successful end to an operation.
func (o Outcome) Succeeded() bool { return o == OutcomeCommitted || o == OutcomeNothingToDo }

// LiveChanged reports whether an operation that ended with o may have
// left something other than the previous release running.
func (o Outcome) LiveChanged() bool {
	switch o {
	case OutcomeCommitted, OutcomeFailedInPlace, OutcomeRollbackFailed, OutcomeUncommitted:
		return true
	}
	return false
}

// Exit statuses of the agent's machine-facing commands. The Result on
// stdout is authoritative; the status only summarises it.
const (
	ExitOK      = 0
	ExitFailed  = 1
	ExitRefused = 2
	ExitConfig  = 3
)

// ExitCode is the status the agent exits with for outcome o.
func (o Outcome) ExitCode() int {
	switch {
	case o.Succeeded():
		return ExitOK
	case o == OutcomeRefused:
		return ExitRefused
	}
	return ExitFailed
}

// MismatchError is an agent that speaks another protocol.
type MismatchError struct {
	// Agent is the protocol the agent speaks (1 for one from before the
	// handshake existed).
	Agent int
	// Where names the deploy target, for the message ("deploy@vps", "local").
	Where string
}

func (e *MismatchError) Error() string {
	return fmt.Sprintf("agent on %s speaks protocol %d, this j-cicd speaks %d: upgrade j-cicd-agent on %s", e.Where, e.Agent, Version, e.Where)
}
