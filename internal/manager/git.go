package manager

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"
)

// fetchEnv makes a fetch fail rather than wait for a person: no credential
// prompt, and ssh in batch mode (no passphrase or host-key question) with a
// connect timeout. An ssh command the user configured is left alone.
func fetchEnv(ctx context.Context, dir string) []string {
	if os.Getenv("GIT_SSH_COMMAND") != "" || os.Getenv("GIT_SSH") != "" {
		return nil
	}
	if out, _ := git(ctx, dir, "config", "--get", "core.sshCommand"); out != "" {
		return nil
	}
	return []string{"GIT_SSH_COMMAND=ssh -o BatchMode=yes -o ConnectTimeout=30"}
}

// fetchTimeout bounds a fetch, retries included, so an unreachable remote
// fails the run rather than hanging it.
const fetchTimeout = 2 * time.Minute

const (
	fetchAttempts   = 5
	fetchRetryPause = 200 * time.Millisecond
)

// fetch fetches refspecs from remote into the repository containing dir. Git
// fails a fetch when another one (a merge's deploy, a person, an agent in
// another worktree) updates the same ref while it runs, so that is retried.
func fetch(ctx context.Context, dir, remote string, refspecs ...string) error {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	// Untranslated messages: this and resolveRelease match on their text.
	env := append(fetchEnv(ctx, dir), "LC_ALL=C")
	args := append([]string{"fetch", "--quiet", "--no-tags", remote}, refspecs...)
	for attempt := 1; ; attempt++ {
		_, err := gitWith(ctx, dir, env, args...)
		if err == nil || attempt == fetchAttempts || !strings.Contains(err.Error(), "cannot lock ref") {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(fetchRetryPause):
		}
	}
}

// git runs a git command in dir and returns its trimmed stdout, with
// stderr folded into the error.
func git(ctx context.Context, dir string, args ...string) (string, error) {
	return gitWith(ctx, dir, nil, args...)
}

// gitWith is git with extra environment variables.
func gitWith(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	// Never wait on a credentials prompt nobody can see.
	cmd.Env = append(append(os.Environ(), "GIT_TERMINAL_PROMPT=0"), env...)
	// A child (ssh) that outlives a cancelled git must not hold Output open.
	cmd.WaitDelay = 5 * time.Second
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return "", fmt.Errorf("git %s: %s", args[0], msg)
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimSpace(string(out)), nil
}

// gitStream runs git in dir with its output sent to w (the run log), for a
// command whose output is worth keeping, like a merge's conflicts.
func gitStream(ctx context.Context, dir string, w io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	cmd.Stdout, cmd.Stderr = w, w
	cmd.WaitDelay = 5 * time.Second
	return cmd.Run()
}

// short is a commit's 12-character form, the one revisions use.
func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}
