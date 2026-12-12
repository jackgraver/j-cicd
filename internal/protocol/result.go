package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Result is the one JSON object the agent writes to stdout when an
// operation ends (its logs go to stderr). It is authoritative: the exit
// status only summarises it.
type Result struct {
	Protocol  int       `json:"protocol"`
	RequestID string    `json:"request_id"`
	Operation Operation `json:"operation"`
	Project   string    `json:"project"`
	Kind      Kind      `json:"kind,omitempty"`
	Revision  string    `json:"revision,omitempty"`
	Outcome   Outcome   `json:"outcome"`
	// PhaseReached is the last phase the operation's journal recorded
	// ("" if it was refused before it had one).
	PhaseReached Phase `json:"phase_reached,omitempty"`
	// FailedPhase is the phase whose next step failed, for an operation
	// that didn't succeed.
	FailedPhase Phase  `json:"failed_phase,omitempty"`
	Error       string `json:"error,omitempty"`
	// Recovered is an earlier, interrupted operation this one resolved
	// first (or superseded), nil if there was none.
	Recovered *Recovered `json:"recovered,omitempty"`
	// OpenJournal is an operation left open when this one ended (a
	// rollback_failed one), nil if none is.
	OpenJournal *Journal `json:"open_journal"`
	// Components are the components the operation concerned, in the
	// project's order.
	Components []Component `json:"components"`
	Started    time.Time   `json:"started,omitzero"`
	Finished   time.Time   `json:"finished,omitzero"`
	// DurationSeconds is Finished - Started, to a tenth of a second.
	DurationSeconds float64 `json:"duration_seconds"`
	// Migrated marks a record the agent built from an older state file.
	Migrated bool `json:"migrated,omitempty"`
}

// Recovered is an interrupted operation that an invocation resolved
// before starting its own.
type Recovered struct {
	RequestID string    `json:"request_id"`
	Operation Operation `json:"operation,omitempty"`
	// Phase is the phase it was interrupted at.
	Phase   Phase   `json:"phase"`
	Outcome Outcome `json:"outcome"`
	Error   string  `json:"error,omitempty"`
}

// Journal describes an operation that is open on the agent: in progress
// (its lock is held) or interrupted.
type Journal struct {
	RequestID  string    `json:"request_id"`
	Operation  Operation `json:"operation,omitempty"`
	Phase      Phase     `json:"phase"`
	InProgress bool      `json:"in_progress"`
}

// Component is one component's part in an operation.
type Component struct {
	// Name is the compose service, the file, ComposeFileComponent or
	// AgentSpecComponent.
	Name string `json:"name"`
	// Changed reports whether the operation tried to change it (it was
	// in the plan), whatever the outcome.
	Changed bool `json:"changed"`
	// From is what ran before, nil if nothing had been deployed.
	From *Release `json:"from,omitempty"`
	// To is the release the operation moved it to.
	To *Release `json:"to,omitempty"`
	// Running is what the agent believes runs once the operation is
	// over, nil if it can't tell (a failed rollback).
	Running *Release `json:"running,omitempty"`
}

// ComposeFileComponent is the component name of a project's compose file.
const ComposeFileComponent = "compose-file"

// AgentSpecComponent is the component name of a project's agent spec.
const AgentSpecComponent = "agent-spec"

// Duration sets DurationSeconds from d, to a tenth of a second.
func (r *Result) Duration(d time.Duration) {
	r.DurationSeconds = d.Round(100 * time.Millisecond).Seconds()
}

// Refused is the Result of a request refused with err before anything was
// done. req may be nil (a manifest that couldn't be read).
func Refused(req *Request, err error) *Result {
	r := &Result{Protocol: Version, Outcome: OutcomeRefused, Error: err.Error(), Components: []Component{}}
	if req != nil {
		r.RequestID, r.Operation, r.Project = req.RequestID, req.Operation, req.Project
	}
	return r
}

// ErrNoResult is agent output that holds no Result.
var ErrNoResult = errors.New("the agent wrote no result")

// ParseResult reads the Result from an agent's stdout. Anything before
// the object (a stray line some tool printed) is skipped: the Result is
// the last JSON object on stdout.
func ParseResult(stdout []byte) (*Result, error) {
	var r Result
	if err := lastObject(stdout, &r); err != nil {
		return nil, err
	}
	if r.Protocol != Version {
		return nil, fmt.Errorf("the agent answered in protocol %d, this j-cicd speaks %d", r.Protocol, Version)
	}
	if r.Outcome == "" {
		return nil, fmt.Errorf("%w (an object with no outcome)", ErrNoResult)
	}
	return &r, nil
}

// Hello is what `j-cicd-agent hello <project>` prints: the protocol it
// speaks and the agent's view of the project, for the build host's
// preflight.
type Hello struct {
	Protocol     int    `json:"protocol"`
	AgentVersion string `json:"agent_version"`
	// Features are what the agent supports beyond the protocol (e.g.
	// "agent_spec"); an agent from before features reports none.
	Features []string      `json:"features,omitempty"`
	Project  *HelloProject `json:"project,omitempty"`
	// OpenJournal is an operation in progress or interrupted.
	OpenJournal *Journal `json:"open_journal"`
}

// HelloProject is a project as the agent's config has it.
type HelloProject struct {
	Name       string           `json:"name"`
	Kind       Kind             `json:"kind"`
	Components []HelloComponent `json:"components"`
	// TimeoutSeconds bounds a deploy; its rollback gets a fresh budget
	// of the same size.
	TimeoutSeconds       float64 `json:"timeout_seconds"`
	HealthTimeoutSeconds float64 `json:"health_timeout_seconds"`
	// WorstCaseSeconds is the longest one operation can take: the deploy
	// budget, a fresh rollback budget, and the pre_swap stop grace. The
	// build host waits at least this long (plus a margin) before it
	// gives up on the agent.
	WorstCaseSeconds float64 `json:"worst_case_seconds"`
}

// HelloComponent is one component a project can deploy.
type HelloComponent struct {
	Name string `json:"name"`
	// Repository is an images project's repository for the service.
	Repository string `json:"repository,omitempty"`
}

// ParseHello reads a Hello from an agent's stdout. A mismatched protocol
// is not an error here: the caller reports it with the host's name.
func ParseHello(stdout []byte) (*Hello, error) {
	var h Hello
	if err := lastObject(stdout, &h); err != nil {
		return nil, err
	}
	if h.Protocol == 0 {
		return nil, errors.New("the agent's hello names no protocol")
	}
	return &h, nil
}

// lastObject decodes the last JSON object in data into v.
func lastObject(data []byte, v any) error {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return ErrNoResult
	}
	// Try from each line that starts an object, last first, so a line of
	// noise before the object doesn't hide it.
	starts := []int{}
	for i := range data {
		if data[i] == '{' && (i == 0 || data[i-1] == '\n') {
			starts = append(starts, i)
		}
	}
	var firstErr error
	for i := len(starts) - 1; i >= 0; i-- {
		dec := json.NewDecoder(bytes.NewReader(data[starts[i]:]))
		var raw json.RawMessage
		err := dec.Decode(&raw)
		if err == nil && dec.More() {
			err = errors.New("more output follows the object")
		}
		if err == nil {
			err = json.Unmarshal(raw, v)
		}
		if err == nil {
			return nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if firstErr == nil {
		return ErrNoResult
	}
	return fmt.Errorf("%w: %v", ErrNoResult, firstErr)
}
