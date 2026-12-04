package agent

import "time"

// Result is how an operation ended: the engine's outcome as a plain
// value. It is persisted as the state's `last` record and is what the
// build host gets back (ADR 0001, "Result"), so the two always agree.
type Result struct {
	RequestID string    `json:"request_id,omitempty"`
	Operation Operation `json:"operation"`
	Project   string    `json:"project"`
	Kind      Kind      `json:"kind,omitempty"`
	Revision  string    `json:"revision,omitempty"`
	Outcome   Outcome   `json:"outcome"`
	// PhaseReached is the furthest phase the operation got to.
	PhaseReached Phase `json:"phase_reached,omitempty"`
	// FailedPhase is the phase whose step failed, if one did.
	FailedPhase Phase  `json:"failed_phase,omitempty"`
	Error       string `json:"error,omitempty"`
	// Recovered is an interrupted (or superseded) earlier operation this
	// invocation resolved before its own.
	Recovered *Recovered `json:"recovered,omitempty"`
	// OpenJournal is the journal left open (rollback_failed), if any.
	OpenJournal *OpenJournal `json:"open_journal,omitempty"`
	// Components is one entry per component the operation touched.
	Components []ComponentResult `json:"components,omitempty"`
	Started    time.Time         `json:"started,omitzero"`
	Finished   time.Time         `json:"finished,omitzero"`
	// Migrated marks a record built from a v1 state file's last_result.
	Migrated bool `json:"migrated,omitempty"`

	// Err is the error the operation failed with (nil if Outcome.OK()).
	Err error `json:"-"`
}

// Recovered describes an interrupted operation resolved first.
type Recovered struct {
	RequestID string    `json:"request_id,omitempty"`
	Operation Operation `json:"operation,omitempty"`
	// Phase is the phase it was interrupted at.
	Phase   Phase   `json:"phase"`
	Outcome Outcome `json:"outcome"`
	Error   string  `json:"error,omitempty"`
}

// OpenJournal summarises a journal still open after the operation.
type OpenJournal struct {
	RequestID string    `json:"request_id,omitempty"`
	Operation Operation `json:"operation,omitempty"`
	Phase     Phase     `json:"phase"`
}

// ComponentResult is one component's part in an operation.
type ComponentResult struct {
	Name    string   `json:"name"`
	Changed bool     `json:"changed"`
	From    *Release `json:"from,omitempty"`
	To      *Release `json:"to,omitempty"`
	// Running is what the agent believes runs once the operation is
	// over; nil when it can't know (a failed rollback).
	Running *Release `json:"running,omitempty"`
}

// OK reports whether the operation succeeded.
func (r *Result) OK() bool { return r != nil && r.Outcome.OK() }
