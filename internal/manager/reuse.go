package manager

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"j-cicd/internal/config"
	"j-cicd/internal/display"
	"j-cicd/internal/pipeline"
	"j-cicd/internal/store"
)

// reuser decides, for each step with reuse:, whether an earlier run's pass
// of it can stand in for running it: same key (the step on the same tree,
// see reuseKey), passed, not itself reused, in a run that started within
// the step's window. It reads the project's recorded runs once.
type reuser struct {
	tree     string
	defsHash string
	runs     []store.Run
	now      time.Time
	disabled bool // --no-reuse: record passes, reuse none
}

// newReuser returns the reuser for a run of cfg's steps on tree, skipping
// the run currentID. With no tree (the steps don't run in a clean
// checkout) nothing is reused or recorded.
func newReuser(st *store.Store, project, tree, currentID string, cfg *config.Config, disabled bool) *reuser {
	r := &reuser{tree: tree, defsHash: stepsHash(cfg), now: time.Now(), disabled: disabled}
	if tree == "" || disabled || st == nil {
		return r
	}
	runs, err := st.Runs(project, 0)
	if err != nil {
		// Reuse saves time; failing to read history just means running
		// the steps.
		return r
	}
	for _, run := range runs {
		if run.ID != currentID {
			r.runs = append(r.runs, run)
		}
	}
	return r
}

// reuse is pipeline.Options.Reuse.
func (r *reuser) reuse(step *config.Step) pipeline.StepReuse {
	if step.Reuse == nil || r.tree == "" {
		return pipeline.StepReuse{}
	}
	res := pipeline.StepReuse{Key: reuseKey(r.tree, r.defsHash, step)}
	since := r.now.Add(-step.Reuse.Duration)
	for _, run := range r.runs {
		if run.StartedAt.Before(since) {
			continue
		}
		for _, s := range run.Stages {
			if s.Kind == pipeline.KindStep && s.ReuseKey == res.Key && s.Status == pipeline.StageOK && s.ReusedFrom == "" {
				kind := run.Kind
				if kind == "" {
					kind = "run"
				}
				res.From = run.ID
				res.Note = fmt.Sprintf("passed in %s %s (started %s)", kind, run.ID, display.Ago(run.StartedAt, r.now))
				return res
			}
		}
	}
	return res
}

// reuseKey identifies step on tree: the same key means the same command,
// in the same directory, after the same steps, on the same source. The
// revision isn't in it, so a step that reads it mustn't have reuse:.
func reuseKey(tree, steps string, step *config.Step) string {
	h := sha256.New()
	fmt.Fprintf(h, "tree %s\nsteps %s\nname %q\nrun %q\ndir %q\n", tree, steps, step.Name, step.Run, step.Dir)
	return hex.EncodeToString(h.Sum(nil))
}

// stepsHash hashes what every step of cfg runs, so a config that changes
// an earlier step (which may leave behind what a later one tests) changes
// every key, even when the config lives outside the tree.
func stepsHash(cfg *config.Config) string {
	type def struct{ Name, Run, Dir, Group string }
	var defs []def
	for _, s := range cfg.Steps {
		defs = append(defs, def{s.Name, s.Run, s.Dir, s.Group})
	}
	data, _ := json.Marshal(defs)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// checkoutTree is the git tree of the clean checkout prep runs in, "" if
// it runs in the project directory as on disk (whose ignored and
// uncommitted files a tree doesn't describe).
func checkoutTree(ctx context.Context, prep *prepared) string {
	if !prep.fresh {
		return ""
	}
	tree, err := git(ctx, prep.dir, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return ""
	}
	return tree
}
