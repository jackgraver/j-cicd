package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// The state file and its journal (ADR 0001, sections 1 and 8).
//
// Each project has one JSON file, <state_dir>/<project>.json, holding its
// committed state (what each component runs and what it rolls back to)
// and, while an operation is under way, the journal of that operation.
// Both live in the same file so a single atomic rename can close the
// journal and advance current/previous together: there is never a moment
// when the two disagree on disk.

// stateVersion is the state file format this agent writes. A file
// without a version is the v1 format, migrated on load (migrate.go).
const stateVersion = 2

// ComposeComponent is the component name of a compose project's compose
// file. Its releases are "sha256:<hex>" of a stored file, or "" for the
// file named in the agent config.
const ComposeComponent = "compose-file"

// SpecComponent is the component name of a compose project's spec (see
// Spec): "sha256:<hex>" of a stored spec, or "" for the agent config's
// own services: and pre_swap.
const SpecComponent = "agent-spec"

// releaseFileComponent reports whether a component is a file the release
// carries (compose file, spec) rather than a service or an installed file.
func releaseFileComponent(name string) bool {
	return name == ComposeComponent || name == SpecComponent
}

// Kind is what a project deploys.
type Kind string

const (
	KindImages Kind = "images"
	KindFiles  Kind = "files"
)

// Operation is what was asked of the agent.
type Operation string

const (
	OpDeploy   Operation = "deploy"
	OpRollback Operation = "rollback"
	OpRecover  Operation = "recover"
)

// Phase is how far an operation has got. It is persisted before the step
// that follows it starts (write-ahead), so after a crash the recorded
// phase bounds what can have happened to the live system.
type Phase string

const (
	// PhaseReceived: lock held, request valid, payload stored. Next:
	// staging. Nothing live has changed.
	PhaseReceived Phase = "received"
	// PhaseStaged: the plan is fixed (resolved releases, from and to).
	// Next: pre_deploy. Nothing live has changed.
	PhaseStaged Phase = "staged"
	// PhasePreDeployed: pre_deploy passed; the pre_swap container's name
	// is recorded. Next: pre_swap. Nothing live has changed.
	PhasePreDeployed Phase = "pre_deployed"
	// PhaseApplying is written immediately before the first live change.
	PhaseApplying Phase = "applying"
	// PhaseHealthy: the new releases passed the full health wait. Next:
	// the commit write.
	PhaseHealthy Phase = "healthy"
	// PhaseRollingBack: the operation failed and is being reverted.
	PhaseRollingBack Phase = "rolling_back"
	// PhaseRollbackFailed: the revert or its health check failed. The
	// journal stays open: it needs an operator.
	PhaseRollbackFailed Phase = "rollback_failed"
)

// Phases lists every phase, in the order a deploy goes through them.
var Phases = []Phase{PhaseReceived, PhaseStaged, PhasePreDeployed, PhaseApplying, PhaseHealthy, PhaseRollingBack, PhaseRollbackFailed}

// Outcome is how an operation ended: the write that closes its journal.
type Outcome string

const (
	// OutcomeCommitted: the new releases passed and are now current.
	OutcomeCommitted Outcome = "committed"
	// OutcomeNothingToDo: everything already ran what was asked.
	OutcomeNothingToDo Outcome = "nothing_to_do"
	// OutcomeAborted: stopped before anything live changed.
	OutcomeAborted Outcome = "aborted"
	// OutcomeRolledBack: failed, and the previous releases run again.
	OutcomeRolledBack Outcome = "rolled_back"
	// OutcomeFailedInPlace: failed, and some component had nothing to
	// roll back to (a first deploy), so its failed release keeps running.
	OutcomeFailedInPlace Outcome = "failed_in_place"
	// OutcomeRollbackFailed: failed, and so did the revert. The journal
	// stays open.
	OutcomeRollbackFailed Outcome = "rollback_failed"
	// OutcomeUncommitted: the new releases passed but the state could
	// not be written; the journal still says healthy, and the next
	// invocation commits.
	OutcomeUncommitted Outcome = "uncommitted"
	// OutcomeSuperseded: an open rollback_failed journal replaced by a
	// new operation (reported in Result.Recovered).
	OutcomeSuperseded Outcome = "superseded"
	// OutcomeRefused: the request was invalid; nothing was attempted.
	OutcomeRefused Outcome = "refused"
)

// OK reports whether the outcome is a success (exit 0).
func (o Outcome) OK() bool { return o == OutcomeCommitted || o == OutcomeNothingToDo }

// Origins of a committed release.
const (
	// OriginDeployed: installed by the agent and passed its health check.
	OriginDeployed = "deployed"
	// OriginAdopted: found on disk rather than installed (a files
	// project's release before its first deploy, or a hand edit).
	OriginAdopted = "adopted"
)

// Release is one release of a component. Ref is what identifies it by
// content: repo@sha256:<hex> for an image, sha256:<hex> for a file or a
// stored compose file ("" for the compose file in the agent config).
type Release struct {
	Ref string `json:"ref"`
	// Tag is what it was deployed as, normally the commit it was built
	// from, for humans; the Ref is what's used.
	Tag string `json:"tag,omitempty"`
	// Since is when it became current (committed releases only).
	Since time.Time `json:"since,omitzero"`
	// Origin is OriginDeployed or OriginAdopted (committed releases only).
	Origin string `json:"origin,omitempty"`
}

// same reports whether two releases are the same content.
func (r Release) same(o Release) bool { return r.Ref == o.Ref }

// bare is r without its commit bookkeeping (Since, Origin).
func (r Release) bare() Release { return Release{Ref: r.Ref, Tag: r.Tag} }

// Label names a release for humans: its tag plus a short digest.
func (r Release) Label() string {
	switch {
	case r.Ref == "":
		return "configured file"
	case r.Tag == "":
		return ShortDigest(r.Ref)
	default:
		return r.Tag + " (" + ShortDigest(r.Ref) + ")"
	}
}

// ShortLabel is Label without the digest when there is a tag.
func (r Release) ShortLabel() string {
	if r.Tag != "" {
		return r.Tag
	}
	if r.Ref == "" {
		return "configured"
	}
	return ShortDigest(r.Ref)
}

// Releases maps a component to one release of it.
type Releases map[string]Release

// Component is the committed state of one component: a compose service,
// a file, or the compose file.
type Component struct {
	// Current is the last release that passed its health check (or was
	// adopted from disk): what runs, and what the next deploy replaces.
	Current *Release `json:"current,omitempty"`
	// Previous is the release Current replaced: a former Current.
	Previous *Release `json:"previous,omitempty"`
}

// Change is one component's part of an operation.
type Change struct {
	Component string `json:"component"`
	// From is the committed release it replaces; nil for a component
	// that never had one (a first deploy), which can't be rolled back.
	From *Release `json:"from"`
	To   Release  `json:"to"`
}

// changed reports whether the change replaces one release by another
// (as opposed to re-applying the same one under a new compose file).
func (c Change) changed() bool { return c.From == nil || !c.From.same(c.To) }

// ChangeRecord is the last committed operation's changes, which is what a
// rollback reverts.
type ChangeRecord struct {
	RequestID string    `json:"request_id,omitempty"`
	Operation Operation `json:"operation"`
	Changes   []Change  `json:"changes"`
	Finished  time.Time `json:"finished,omitzero"`
}

// Journal is the operation in progress, persisted before each step.
type Journal struct {
	RequestID string    `json:"request_id"`
	Operation Operation `json:"operation"`
	Kind      Kind      `json:"kind"`
	Revision  string    `json:"revision,omitempty"`
	// PID is the agent process running it; with the lock held, the
	// operation is in progress, otherwise it was interrupted.
	PID     int       `json:"pid"`
	Started time.Time `json:"started"`
	Phase   Phase     `json:"phase"`
	// Changes is the plan, from PhaseStaged on.
	Changes []Change `json:"changes,omitempty"`
	// Adopt is what staging found on disk that the state didn't record
	// (files drift), committed whatever the outcome.
	Adopt Releases `json:"adopt,omitempty"`
	// PreSwapContainer is the name of the pre_swap container, recorded
	// before it starts so an interrupted one can be stopped.
	PreSwapContainer string `json:"pre_swap_container,omitempty"`
	// FailedPhase and Error say why an operation is rolling back.
	FailedPhase Phase  `json:"failed_phase,omitempty"`
	Error       string `json:"error,omitempty"`
}

// State is everything the agent keeps about one project: its committed
// components, the last committed change (what a rollback reverts), the
// record of the last operation, and the journal of the one in progress.
type State struct {
	Version    int                   `json:"version"`
	Components map[string]*Component `json:"components"`
	LastChange *ChangeRecord         `json:"last_change,omitempty"`
	// Last is the Result of the most recent operation.
	Last    *Result  `json:"last,omitempty"`
	Journal *Journal `json:"journal"`

	// migratedFrom is 1 when this was read from a v1 file: the first
	// write keeps a copy of that file (<project>.json.v1).
	migratedFrom int
}

func newState() *State {
	return &State{Version: stateVersion, Components: map[string]*Component{}}
}

// Committed returns every component's current release.
func (s *State) Committed() Releases {
	out := Releases{}
	for name, c := range s.Components {
		if c != nil && c.Current != nil {
			out[name] = *c.Current
		}
	}
	return out
}

func (s *State) component(name string) *Component {
	c := s.Components[name]
	if c == nil {
		c = &Component{}
		s.Components[name] = c
	}
	return c
}

func statePath(stateDir, project string) string {
	return filepath.Join(stateDir, project+".json")
}

// errNewerState refuses state this agent can't read: guessing at a
// journal it doesn't understand could claim the wrong thing is running.
var errNewerState = errors.New("state written by a newer j-cicd-agent")

// parseState reads either format; v1 is migrated in memory.
func parseState(data []byte) (*State, error) {
	var probe struct {
		Version *int `json:"version"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return nil, err
	}
	if probe.Version == nil {
		var v1 v1State
		if err := json.Unmarshal(data, &v1); err != nil {
			return nil, err
		}
		st := migrateV1(&v1)
		st.migratedFrom = 1
		return st, nil
	}
	if *probe.Version > stateVersion {
		return nil, fmt.Errorf("%w (version %d; this agent knows up to %d): upgrade j-cicd-agent", errNewerState, *probe.Version, stateVersion)
	}
	st := newState()
	if err := json.Unmarshal(data, st); err != nil {
		return nil, err
	}
	if st.Components == nil {
		st.Components = map[string]*Component{}
	}
	return st, nil
}

// LoadState reads a project's state, in either format, without writing
// anything. A project that has never been deployed has empty state.
func LoadState(stateDir, project string) (*State, error) {
	return stateStore{dir: stateDir, fs: osFS{}}.load(project)
}

// fileSystem is what the state store needs from the filesystem, so tests
// can fail a write.
type fileSystem interface {
	ReadFile(path string) ([]byte, error)
	// WriteFile replaces path with data atomically and durably.
	WriteFile(path string, data []byte) error
}

// stateStore loads and saves project state files in a directory.
type stateStore struct {
	dir string
	fs  fileSystem
}

func (s stateStore) load(project string) (*State, error) {
	path := statePath(s.dir, project)
	data, err := s.fs.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return newState(), nil
	}
	if err != nil {
		return nil, err
	}
	st, err := parseState(data)
	if err != nil {
		return nil, fmt.Errorf("corrupt state file %s: %w", path, err)
	}
	return st, nil
}

// save writes st as the project's state. The first write after a
// migration first keeps the v1 file as <project>.json.v1, so the
// migration can be undone by hand.
func (s stateStore) save(project string, st *State) error {
	path := statePath(s.dir, project)
	if st.migratedFrom == 1 {
		if old, err := s.fs.ReadFile(path); err == nil {
			if _, err := s.fs.ReadFile(path + ".v1"); errors.Is(err, fs.ErrNotExist) {
				if err := s.fs.WriteFile(path+".v1", old); err != nil {
					return fmt.Errorf("keeping the v1 state file: %w", err)
				}
			}
		}
	}
	st.Version = stateVersion
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := s.fs.WriteFile(path, append(data, '\n')); err != nil {
		return err
	}
	st.migratedFrom = 0
	return nil
}

// osFS is the real filesystem.
type osFS struct{}

func (osFS) ReadFile(path string) ([]byte, error) { return os.ReadFile(path) }

// WriteFile writes a temp file beside path, fsyncs it, renames it over
// path and fsyncs the directory, so the new contents survive a power
// loss once it returns, and a crash at any point leaves either the old
// file or the new one.
func (osFS) WriteFile(path string, data []byte) error {
	return writeFileAtomic(path, data, 0o600)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once renamed
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return syncDirErr(dir)
}

// syncDirErr makes a rename in dir durable. Filesystems that can't sync
// a directory (EINVAL) are not an error.
func syncDirErr(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil && !errors.Is(err, syscall.EINVAL) {
		return err
	}
	return nil
}

// InProgress reports whether an operation on the project holds its lock
// right now. With a journal open and the lock free, the operation was
// interrupted and the next invocation recovers it.
func InProgress(stateDir, project string) (bool, error) {
	return lockHeld(filepath.Join(stateDir, project+".lock"))
}

// RecoveryPlan says, for humans, what recovery will do with a journal
// left at its phase.
func (j *Journal) RecoveryPlan() string {
	switch j.Phase {
	case PhaseReceived, PhaseStaged:
		return "nothing live changed: it will be closed as aborted"
	case PhasePreDeployed:
		return "nothing live changed: its pre_swap container (if any) will be stopped and it will be closed as aborted"
	case PhaseApplying, PhaseRollingBack:
		return "it may have changed what runs: it will be rolled back to the releases it replaced"
	case PhaseHealthy:
		return "it passed its health check: it will be committed if it still passes, else rolled back"
	case PhaseRollbackFailed:
		return "its rollback failed and needs attention: `j-cicd-agent rollback` retries it, a deploy replaces it"
	default:
		return "unknown phase"
	}
}
