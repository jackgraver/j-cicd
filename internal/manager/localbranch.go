package manager

import (
	"context"
	"strings"
)

// quietDivergence drops the paragraph of advice git adds when a
// fast-forward isn't possible.
var quietDivergence = []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=advice.diverging", "GIT_CONFIG_VALUE_0=false"}

// updateLocalBranch fast-forwards the project's checkout to the base branch
// a PR was just merged into. Only a checkout on that branch moves, and git
// refuses if local commits or changes are in the way. It only warns on
// failure: the PR is already merged.
func updateLocalBranch(ctx context.Context, m *mergeSetup, env *runEnv) {
	branch := m.pr.BaseRefName
	if on, err := git(ctx, m.dir, "symbolic-ref", "--quiet", "--short", "HEAD"); err != nil || on != branch {
		env.log.Printf("local %s not updated: %s is not on it", branch, m.dir)
		return
	}
	upstream := "refs/remotes/" + m.remote + "/" + branch
	if err := fetch(ctx, m.dir, m.remote, "+refs/heads/"+branch+":"+upstream); err != nil {
		env.warnf("PR #%d is merged, but local %s wasn't updated: %v", m.pr.Number, branch, err)
		return
	}
	// Killing git while it writes files would leave the checkout half
	// updated and its index locked. merge.autoStash would reapply conflicting
	// changes with conflict markers and still succeed.
	if _, err := gitWith(context.WithoutCancel(ctx), m.dir, quietDivergence, "merge", "--ff-only", "--no-autostash", "--quiet", upstream); err != nil {
		reason := strings.Join(strings.Fields(err.Error()), " ")
		env.warnf("PR #%d is merged, but local %s wasn't updated: %s", m.pr.Number, branch, reason)
		return
	}
	env.log.Printf("updated local %s in %s", branch, m.dir)
}
