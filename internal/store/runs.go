package store

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Status is where a run is in its life.
type Status string

const (
	StatusRunning   Status = "running"
	StatusSuccess   Status = "success"
	StatusFailed    Status = "failed"
	StatusCancelled Status = "cancelled"
	// StatusInterrupted is a run whose process went away without
	// recording an outcome (killed, crashed, machine rebooted).
	StatusInterrupted Status = "interrupted"
)

// Done reports whether the run has finished, one way or another.
func (s Status) Done() bool { return s != StatusRunning }

// DefaultKeepRuns is how many finished runs per project are kept before
// the oldest are pruned. Each one carries a full build log, so history
// can't be allowed to grow without bound.
const DefaultKeepRuns = 50

// DefaultKeepChecks is how many finished check and merge runs per project
// are kept. They are counted apart from the other runs so a busy feature
// branch can't prune the deploy history.
const DefaultKeepChecks = 10

// KindRollback marks a run that reverted the project's last deploy
// instead of running its pipeline.
const KindRollback = "rollback"

// KindCheck marks a run that only ran the config's steps (`j-cicd check`):
// nothing built into an image, pushed or deployed.
const KindCheck = "check"

// KindMerge marks a run that tested a pull request merged into its base
// and, if that passed, merged it on GitHub (`j-cicd merge`).
const KindMerge = "merge"

// SideRun reports whether a run of kind is beside the project's releases
// rather than one of them (a check or a merge): it doesn't count as the
// project's latest run or make it busy, and is pruned apart from releases,
// so a busy stream of PRs can't hide a failed deploy or prune its history.
func SideRun(kind string) bool { return kind == KindCheck || kind == KindMerge }

// Run is one recorded pipeline run.
type Run struct {
	ID      string `json:"id"`
	Project string `json:"project"`
	// Kind is "" for a pipeline run, KindRollback, KindCheck or KindMerge.
	Kind   string `json:"kind,omitempty"`
	Dir    string `json:"dir"`
	Config string `json:"config"`
	// Revision is the git revision the run built ("" if not a git tree).
	Revision string `json:"revision,omitempty"`
	// Tree is the git tree of the clean checkout the run's steps ran in
	// ("" if they ran in the project directory as on disk): what a pass of
	// a reusable step is a pass on.
	Tree string `json:"tree,omitempty"`
	Push bool   `json:"push"`
	// Images are the images this run pushed, with the registry digest
	// each resolved to; Deployed is whether the deploy stage then handed
	// them to DeployHost. Both are empty for a run that didn't get that far.
	Images []RunImage `json:"images,omitempty"`
	// Artifacts are the files the steps built, by sha256 (what an
	// artifacts deploy sends).
	Artifacts []RunArtifact `json:"artifacts,omitempty"`
	Deployed  bool          `json:"deployed,omitempty"`
	// Verified are the post-deploy checks that passed.
	Verified   []RunVerify `json:"verified,omitempty"`
	DeployHost string      `json:"deploy_host,omitempty"`
	// Stages are the pipeline's stages in the order they ran, each with its
	// outcome and duration. Failure says what stopped a failed run, in
	// fields a program can read; Error is the same thing as one sentence.
	Stages  []RunStage  `json:"stages,omitempty"`
	Failure *RunFailure `json:"failure,omitempty"`
	// Agent is how the deploy host's agent says the run's deploy or
	// rollback ended, nil if the run didn't reach it or no answer came.
	Agent *RunAgent `json:"agent,omitempty"`
	// PR is the pull request a merge run tested and merged.
	PR         *RunPR    `json:"pr,omitempty"`
	Status     Status    `json:"status"`
	Error      string    `json:"error,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
	// PID is the j-cicd process executing the run. It's how a run that
	// died without finishing is told apart from one still going, and what
	// a UI signals to cancel it.
	PID int `json:"pid"`
}

// RunStage is one stage of a run: a step, an image build or push, the
// deploy, a verify.
type RunStage struct {
	Name string `json:"name"`
	// Kind is step, build, push, artifacts, deploy, verify, docker-check,
	// preflight or rollback.
	Kind string `json:"kind"`
	// Status is ok, failed or running.
	Status string `json:"status"`
	// StartedAt is when the stage began. It is missing (zero) in records
	// from before it was kept.
	StartedAt time.Time `json:"started_at,omitzero"`
	Seconds   float64   `json:"seconds"`
	// ExitCode is the failing command's exit status, when it had one.
	ExitCode *int `json:"exit_code,omitempty"`
	TimedOut bool `json:"timed_out,omitempty"`
	// Group is the step's group: in the config; steps that share one ran in
	// parallel.
	Group string `json:"group,omitempty"`
	// ReuseKey identifies a step with reuse: on the run's tree; a passed
	// stage with one is a pass a later run can reuse.
	ReuseKey string `json:"reuse_key,omitempty"`
	// ReusedFrom is the run whose pass of this step was reused instead of
	// running it.
	ReusedFrom string `json:"reused_from,omitempty"`
}

// Failure kinds that aren't a pipeline stage's.
const (
	FailureConfig    = "config"
	FailureCancelled = "cancelled"
	FailureRun       = "run" // anything else that stopped the run before or outside a stage
)

// Failure kinds of a deploy (or rollback) that the agent ended without
// success, from the outcome in its answer. They say what is live now.
const (
	// FailureDeployAborted: the agent stopped before changing anything.
	FailureDeployAborted = "deploy-aborted"
	// FailureDeployRolledBack: the new release failed and the previous one
	// is running again.
	FailureDeployRolledBack = "deploy-rolled-back"
	// FailureRollbackFailed: the new release failed and the agent couldn't
	// put the previous one back (or there was none): production needs a
	// human.
	FailureRollbackFailed = "rollback-failed"
	// FailureDeployUncommitted: the new release passed and is running, but
	// the agent couldn't record it.
	FailureDeployUncommitted = "deploy-uncommitted"
	// FailureDeployOutcomeUnknown: no answer came from the agent (the
	// connection dropped, the agent died), so nobody knows how it ended.
	FailureDeployOutcomeUnknown = "deploy-outcome-unknown"
)

// RunAgent is the agent's answer to a run's deploy or rollback.
type RunAgent struct {
	// Host is where the agent ran (the ssh destination, or "local") and
	// Project the project in its config.
	Host    string `json:"host"`
	Project string `json:"project"`
	// Outcome is committed, nothing_to_do, aborted, rolled_back,
	// failed_in_place, rollback_failed, uncommitted or refused, or unknown
	// when no answer came.
	Outcome      string `json:"outcome"`
	PhaseReached string `json:"phase_reached,omitempty"`
	FailedPhase  string `json:"failed_phase,omitempty"`
	Error        string `json:"error,omitempty"`
	// Components are what the operation concerned: each one's release
	// before, the one it moved to, and what runs now.
	Components []RunComponent `json:"components,omitempty"`
}

// RunComponent is one compose service, file or compose file of a deploy.
type RunComponent struct {
	Name    string      `json:"name"`
	Changed bool        `json:"changed"`
	From    *RunRelease `json:"from,omitempty"`
	To      *RunRelease `json:"to,omitempty"`
	Running *RunRelease `json:"running,omitempty"`
}

// RunRelease is one release of a component: its content ref (digest or
// hash) and the tag (commit) it was deployed as.
type RunRelease struct {
	Ref string `json:"ref"`
	Tag string `json:"tag,omitempty"`
}

// RunFailure is why a run did not succeed.
type RunFailure struct {
	// Kind is a stage kind (see RunStage), or FailureConfig,
	// FailureCancelled or FailureRun.
	Kind string `json:"kind"`
	// Stage names the failing stage, "" if the failure wasn't in one.
	Stage    string `json:"stage,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`
	TimedOut bool   `json:"timed_out,omitempty"`
	Message  string `json:"message"`
	// Tail is the end of the failing stage's output, cleaned of colour
	// codes and progress-bar redraws, so a reader needn't fetch the log.
	Tail []string `json:"tail,omitempty"`
}

// RunPR is the pull request of a merge run: what was tested, and what the
// merge on GitHub produced.
type RunPR struct {
	Number int    `json:"number"`
	Title  string `json:"title,omitempty"`
	URL    string `json:"url,omitempty"`
	// Base is the branch it merges into; BaseCommit is that branch's commit
	// the trial merge was made on and tested.
	Base       string `json:"base"`
	BaseCommit string `json:"base_commit,omitempty"`
	// Head is the PR's head commit that was tested (and that GitHub must
	// still have for the merge to go ahead).
	Head   string `json:"head"`
	Method string `json:"method"`
	// With are the other projects of the repository whose steps ran too.
	With []string `json:"with,omitempty"`
	// Merged is whether GitHub merged it; MergeCommit is the commit that
	// produced on Base.
	Merged      bool   `json:"merged"`
	MergeCommit string `json:"merge_commit,omitempty"`
}

// RunVerify is a post-deploy check that passed: how many requests it took
// and how long, until the site served the new release.
type RunVerify struct {
	URL      string  `json:"url"`
	Attempts int     `json:"attempts"`
	Seconds  float64 `json:"seconds"`
}

// RunArtifact is one artifact a run built.
type RunArtifact struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// RunImage is one image a run built and pushed.
type RunImage struct {
	Name       string   `json:"name"`
	Repository string   `json:"repository"`
	Tags       []string `json:"tags"`
	// Digest is the registry's content hash for the push (sha256:...),
	// "" if it couldn't be read back.
	Digest string `json:"digest,omitempty"`
}

// Duration is how long the run took, or has taken so far.
func (r Run) Duration() time.Duration {
	end := r.FinishedAt
	if end.IsZero() {
		end = time.Now()
	}
	return end.Sub(r.StartedAt)
}

func (s *Store) runDir(id string) string { return filepath.Join(s.root, "runs", id) }

// LogPath is the file holding a run's combined output.
func (s *Store) LogPath(id string) string { return filepath.Join(s.runDir(id), "output.log") }

func (s *Store) runPath(id string) string { return filepath.Join(s.runDir(id), "run.json") }

// newRunID returns an ID that sorts by start time, with a random suffix so
// two runs started in the same second don't collide.
func newRunID(now time.Time) (string, error) {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return now.UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b[:]), nil
}

// RunHandle is a run in progress, owned by the process executing it.
type RunHandle struct {
	s   *Store
	Run Run
	// Log receives the run's output. Finish closes it.
	Log *os.File
}

// StartRun records the start of a run of r.Project and opens its log. ID,
// StartedAt, Status and PID are filled in.
func (s *Store) StartRun(r Run) (*RunHandle, error) {
	now := time.Now()
	id, err := newRunID(now)
	if err != nil {
		return nil, err
	}
	r.ID, r.StartedAt, r.Status, r.PID = id, now.UTC(), StatusRunning, os.Getpid()
	r.FinishedAt = time.Time{}

	if err := os.MkdirAll(s.runDir(id), 0o755); err != nil {
		return nil, fmt.Errorf("creating run dir: %w", err)
	}
	logFile, err := os.Create(s.LogPath(id))
	if err != nil {
		return nil, fmt.Errorf("creating run log: %w", err)
	}
	if err := writeJSON(s.runPath(id), r); err != nil {
		logFile.Close()
		return nil, fmt.Errorf("recording run: %w", err)
	}

	// Pruning is housekeeping: a failure here mustn't stop the run.
	_ = s.prune(r.Project, DefaultKeepRuns)
	return &RunHandle{s: s, Run: r, Log: logFile}, nil
}

// Save writes the run record as it stands, so readers of the store see
// progress (the stages so far) before the run finishes.
func (h *RunHandle) Save() error { return writeJSON(h.s.runPath(h.Run.ID), h.Run) }

// Finish records the run's outcome and closes its log. errMsg is the
// failure reason, if any.
func (h *RunHandle) Finish(status Status, errMsg string) error {
	h.Run.Status = status
	h.Run.Error = errMsg
	h.Run.FinishedAt = time.Now().UTC()
	closeErr := h.Log.Close()
	if err := writeJSON(h.s.runPath(h.Run.ID), h.Run); err != nil {
		return fmt.Errorf("recording run result: %w", err)
	}
	return closeErr
}

// GetRun returns the run with the given ID.
func (s *Store) GetRun(id string) (Run, error) {
	// An ID is a single path element; anything else could read outside
	// the runs dir.
	if id == "" || strings.ContainsAny(id, `/\`) || id == "." || id == ".." {
		return Run{}, fmt.Errorf("run %q: %w", id, ErrNotFound)
	}
	var r Run
	if err := readJSON(s.runPath(id), &r); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Run{}, fmt.Errorf("run %q: %w", id, ErrNotFound)
		}
		return Run{}, err
	}
	return s.reconcile(r), nil
}

// Runs returns recorded runs of project ("" for every project), newest
// first. limit <= 0 means no limit.
func (s *Store) Runs(project string, limit int) ([]Run, error) {
	entries, err := os.ReadDir(filepath.Join(s.root, "runs"))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	// IDs sort by start time, so newest-first is a reverse name sort.
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() > entries[j].Name() })

	var runs []Run
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		var r Run
		if err := readJSON(s.runPath(e.Name()), &r); err != nil {
			// A run dir caught between mkdir and its first write, or
			// mangled by hand: skip it rather than hide all history.
			continue
		}
		if project != "" && r.Project != project {
			continue
		}
		runs = append(runs, s.reconcile(r))
		if limit > 0 && len(runs) == limit {
			break
		}
	}
	return runs, nil
}

// LastRuns returns the most recent run of each project that has one.
func (s *Store) LastRuns() (map[string]Run, error) {
	runs, err := s.Runs("", 0)
	if err != nil {
		return nil, err
	}
	last := make(map[string]Run)
	for _, r := range runs {
		if SideRun(r.Kind) {
			continue // a passing check or merge must not hide a failed deploy
		}
		if _, seen := last[r.Project]; !seen {
			last[r.Project] = r
		}
	}
	return last, nil
}

// reconcile turns a "running" record whose process is gone into an
// interrupted one, and saves that so it only has to be worked out once.
func (s *Store) reconcile(r Run) Run {
	if r.Status != StatusRunning || r.PID == os.Getpid() || processAlive(r.PID) {
		return r
	}
	r.Status = StatusInterrupted
	r.Error = "the j-cicd process running this stopped without recording a result"
	if info, err := os.Stat(s.LogPath(r.ID)); err == nil {
		r.FinishedAt = info.ModTime().UTC()
	}
	_ = writeJSON(s.runPath(r.ID), r)
	return r
}

// prune deletes all but the newest keep finished runs of project.
func (s *Store) prune(project string, keep int) error {
	runs, err := s.Runs(project, 0)
	if err != nil {
		return err
	}
	finished, checks := 0, 0
	for _, r := range runs {
		if !r.Status.Done() {
			continue
		}
		over := false
		if SideRun(r.Kind) {
			checks++
			over = checks > DefaultKeepChecks
		} else {
			finished++
			over = finished > keep
		}
		if over {
			if err := os.RemoveAll(s.runDir(r.ID)); err != nil {
				return err
			}
		}
	}
	return nil
}
