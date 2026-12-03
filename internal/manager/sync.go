package manager

import (
	"context"
	"fmt"
)

// syncWarning says how what a run builds stands against what it could have
// built instead, so it's never a guess whether a build includes commits
// that haven't been pushed. rel is nil for a run without a release branch,
// which builds the checked-out HEAD. It compares against the last fetch
// (a remote release was fetched just now); j-cicd never touches the
// network for this. "" means nothing to say, or no upstream to compare with.
func syncWarning(ctx context.Context, dir string, rel *release) string {
	s, ok := releaseSync(ctx, dir, rel)
	if !ok {
		return ""
	}
	return syncNote(rel, s)
}

// syncNote is the warning for a sync status ("" if there is nothing to say).
func syncNote(rel *release, s syncStatus) string {
	if rel != nil && rel.remote != "" {
		return formatRemoteSync(rel.branch, s.Upstream, s.Ahead)
	}
	ref := "HEAD"
	if rel != nil {
		ref = rel.branch
	}
	return formatSync(refName(ref), s.Upstream, s.Ahead, s.Behind)
}

// releaseSync compares the ref a run is about to build with its upstream.
// For a remote release it's the local branch against the remote's copy
// (ok is false if there's no local branch), so Ahead counts commits that
// exist only locally and are not in the build.
func releaseSync(ctx context.Context, dir string, rel *release) (syncStatus, bool) {
	switch {
	case rel == nil:
		return upstreamSync(ctx, dir, "HEAD")
	case rel.remote == "":
		return upstreamSync(ctx, dir, rel.branch)
	}
	remoteRef := rel.remote + "/" + rel.branch
	counts, err := git(ctx, dir, "rev-list", "--left-right", "--count", "refs/heads/"+rel.branch+"...refs/remotes/"+remoteRef)
	if err != nil {
		return syncStatus{}, false
	}
	s := syncStatus{Upstream: remoteRef}
	if _, err := fmt.Sscanf(counts, "%d %d", &s.Ahead, &s.Behind); err != nil {
		return syncStatus{}, false
	}
	return s, true
}

// syncStatus is how a local ref stands against its upstream.
type syncStatus struct {
	Upstream      string
	Ahead, Behind int
}

// upstreamSync compares ref with its configured upstream as of the last
// fetch. ok is false when there's no upstream to compare with.
func upstreamSync(ctx context.Context, dir, ref string) (syncStatus, bool) {
	upstream, err := git(ctx, dir, "rev-parse", "--abbrev-ref", "--symbolic-full-name", ref+"@{upstream}")
	if err != nil {
		return syncStatus{}, false
	}
	counts, err := git(ctx, dir, "rev-list", "--left-right", "--count", ref+"..."+upstream)
	if err != nil {
		return syncStatus{}, false
	}
	s := syncStatus{Upstream: upstream}
	if _, err := fmt.Sscanf(counts, "%d %d", &s.Ahead, &s.Behind); err != nil {
		return syncStatus{}, false
	}
	return s, true
}

func refName(ref string) string {
	if ref == "HEAD" {
		return "the checked-out branch"
	}
	return ref
}

func formatSync(name, upstream string, ahead, behind int) string {
	plural := func(n int) string {
		if n == 1 {
			return "1 commit"
		}
		return fmt.Sprintf("%d commits", n)
	}
	switch {
	case ahead > 0 && behind > 0:
		return fmt.Sprintf("local %s has diverged from %s (%s ahead, %s behind, as of the last fetch); j-cicd builds the local one", name, upstream, plural(ahead), plural(behind))
	case ahead > 0:
		return fmt.Sprintf("local %s is %s ahead of %s (not pushed); j-cicd builds the local one, so those commits are included", name, plural(ahead), upstream)
	case behind > 0:
		return fmt.Sprintf("local %s is %s behind %s (as of the last fetch); j-cicd builds the local one, without them", name, plural(behind), upstream)
	}
	return ""
}

// formatRemoteSync warns about local commits a build of the remote's copy
// leaves out. Being behind is the point of building the remote, so it
// isn't mentioned.
func formatRemoteSync(branch, upstream string, ahead int) string {
	if ahead == 0 {
		return ""
	}
	n := fmt.Sprintf("%d commits", ahead)
	if ahead == 1 {
		n = "1 commit"
	}
	return fmt.Sprintf("local %s has %s not on %s (unpushed); they are not in this build", branch, n, upstream)
}
