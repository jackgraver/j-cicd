// Package github is j-cicd's view of a GitHub pull request, read and merged
// through the gh CLI, so authentication is whatever `gh auth login` already
// set up (the way docker credentials are `docker login`'s).
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// PR is what j-cicd needs to know about a pull request.
type PR struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	URL    string `json:"url"`
	// State is OPEN, CLOSED or MERGED.
	State   string `json:"state"`
	IsDraft bool   `json:"isDraft"`
	// Mergeable is MERGEABLE, CONFLICTING or UNKNOWN (GitHub hasn't worked
	// it out yet).
	Mergeable   string `json:"mergeable"`
	BaseRefName string `json:"baseRefName"`
	HeadRefName string `json:"headRefName"`
	HeadRefOid  string `json:"headRefOid"`
	// IsCrossRepository is a PR from a fork rather than a branch of the
	// repository itself.
	IsCrossRepository   bool `json:"isCrossRepository"`
	HeadRepositoryOwner *struct {
		Login string `json:"login"`
	} `json:"headRepositoryOwner"`
	MergeCommit *struct {
		Oid string `json:"oid"`
	} `json:"mergeCommit"`
}

// MergeCommitSHA is the commit the merge produced on the base branch, or ""
// if it isn't merged.
func (p PR) MergeCommitSHA() string {
	if p.MergeCommit == nil {
		return ""
	}
	return p.MergeCommit.Oid
}

// ForkOwner is who owns the fork a cross-repository PR comes from ("" if
// unknown).
func (p PR) ForkOwner() string {
	if p.HeadRepositoryOwner == nil {
		return ""
	}
	return p.HeadRepositoryOwner.Login
}

// Merge methods, as gh pr merge names them.
const (
	MethodMerge  = "merge"
	MethodSquash = "squash"
	MethodRebase = "rebase"
)

// ValidMethod reports whether m is a merge method.
func ValidMethod(m string) bool {
	return m == MethodMerge || m == MethodSquash || m == MethodRebase
}

// CLI talks to one repository through gh.
type CLI struct {
	// Repo is OWNER/REPO, passed to every gh call so it never has to guess
	// from the directory's remotes (it could pick an "upstream" remote while
	// git fetches origin).
	Repo string
	// Dir is where gh runs. Nothing in it is changed.
	Dir string
}

// commandTimeout bounds each gh call, so an unreachable GitHub fails the
// merge rather than hanging it.
const commandTimeout = 2 * time.Minute

const prFields = "number,title,url,state,isDraft,mergeable,baseRefName,headRefName,headRefOid,isCrossRepository,headRepositoryOwner,mergeCommit"

// View reads pull request number.
func (c CLI) View(ctx context.Context, number int) (PR, error) {
	out, err := c.gh(ctx, "pr", "view", strconv.Itoa(number), "--repo", c.Repo, "--json", prFields)
	if err != nil {
		return PR{}, err
	}
	var pr PR
	if err := json.Unmarshal(out, &pr); err != nil {
		return PR{}, fmt.Errorf("reading gh pr view output: %w", err)
	}
	return pr, nil
}

// Merge merges pull request number with method, provided its head is still
// headSHA: a commit pushed after the caller tested it makes GitHub refuse.
func (c CLI) Merge(ctx context.Context, number int, method, headSHA string) error {
	if !ValidMethod(method) {
		return fmt.Errorf("unknown merge method %q", method)
	}
	_, err := c.gh(ctx, "pr", "merge", strconv.Itoa(number), "--repo", c.Repo, "--"+method, "--match-head-commit", headSHA)
	return err
}

// DefaultBranch is the repository's default branch, which a PR merges into
// when the config names no branch:.
func (c CLI) DefaultBranch(ctx context.Context) (string, error) {
	out, err := c.gh(ctx, "repo", "view", c.Repo, "--json", "defaultBranchRef", "--jq", ".defaultBranchRef.name")
	if err != nil {
		return "", err
	}
	branch := strings.TrimSpace(string(out))
	if branch == "" {
		return "", fmt.Errorf("gh repo view: %s has no default branch", c.Repo)
	}
	return branch, nil
}

func (c CLI) gh(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Dir = c.Dir
	// Never prompt: there's nobody to answer.
	cmd.Env = append(os.Environ(), "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1")
	cmd.WaitDelay = 5 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("gh %s %s: %s", args[0], args[1], msg)
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("gh %s %s: timed out after %s", args[0], args[1], commandTimeout)
		}
		return nil, fmt.Errorf("gh %s %s: %w", args[0], args[1], err)
	}
	return out, nil
}

var remoteRe = regexp.MustCompile(`github\.com[:/]([^/]+)/([^/]+?)(\.git)?/?$`)

// RepoFromURL returns OWNER/REPO for a GitHub remote URL (https or ssh), and
// false for anything else.
func RepoFromURL(url string) (string, bool) {
	m := remoteRe.FindStringSubmatch(strings.TrimSpace(url))
	if m == nil {
		return "", false
	}
	return m[1] + "/" + m[2], true
}
