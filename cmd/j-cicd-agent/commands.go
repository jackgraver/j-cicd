package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"text/tabwriter"

	"j-cicd/internal/agent"
	"j-cicd/internal/cli"
)

// version can be stamped at build time (-ldflags "-X main.version=v1.2");
// otherwise cli.Version falls back to the git revision Go recorded.
var version string

// configEnv lets the ssh command on the build host point at a
// non-default config without needing flags in a particular place.
const configEnv = "J_CICD_AGENT_CONFIG"

func loadConfig(path string) (*agent.Config, error) {
	cfg, err := agent.LoadConfig(path)
	if err != nil {
		return nil, &cli.ExitError{Code: cli.ExitConfig, Err: fmt.Errorf("load config: %w", err)}
	}
	return cfg, nil
}

// maxCompose bounds a compose file sent with a deploy. It arrives inside
// the ssh command line, which the kernel caps at 128 KiB per argument.
const maxCompose = 64 << 10

// deployOpts is `deploy`'s flags, and the compose file its Validate
// decoded.
type deployOpts struct {
	ComposeB64     string `flag:"compose-b64" value:"base64" help:"the release's compose file, base64-encoded (sent by j-cicd run)"`
	ArtifactsStdin bool   `flag:"artifacts-stdin" help:"read the files being deployed from stdin, as a tar (sent by j-cicd run)"`
	Revision       string `flag:"revision" value:"rev" help:"the revision the files were built from (for the record and check:)"`

	compose []byte
}

// Validate decodes --compose-b64, bounding its size.
func (o *deployOpts) Validate(*invocation) error {
	if o.ComposeB64 == "" {
		return nil
	}
	var err error
	if o.compose, err = base64.StdEncoding.DecodeString(o.ComposeB64); err != nil {
		return fmt.Errorf("--compose-b64: %w", err)
	}
	if len(o.compose) == 0 || len(o.compose) > maxCompose {
		return fmt.Errorf("--compose-b64: compose file must be 1 byte to %d KiB, got %d bytes", maxCompose>>10, len(o.compose))
	}
	return nil
}

func cmdDeploy(ctx context.Context, inv *invocation, o *deployOpts) error {
	cfg, err := loadConfig(inv.configPath())
	if err != nil {
		return err
	}
	a := agent.New(cfg, agent.Options{})
	proj, err := cfg.Project(inv.Args[0])
	if err != nil {
		return err
	}
	refs := inv.Args[1:]
	if proj.IsFiles() {
		if o.compose != nil {
			return cli.UsageError(errors.New("--compose-b64 goes with images; project " + proj.Name + " installs files"))
		}
		var in io.Reader
		if o.ArtifactsStdin {
			in = os.Stdin
		}
		err = a.DeployFiles(ctx, proj.Name, refs, o.Revision, in)
	} else {
		if o.ArtifactsStdin || o.Revision != "" {
			return cli.UsageError(errors.New("--artifacts-stdin and --revision go with files; project " + proj.Name + " runs compose services"))
		}
		err = a.Deploy(ctx, proj.Name, refs, o.compose)
	}
	if err != nil {
		return fmt.Errorf("deploy failed: %w", err)
	}
	return nil
}

func cmdRollback(ctx context.Context, inv *invocation, _ *noOpts) error {
	cfg, err := loadConfig(inv.configPath())
	if err != nil {
		return err
	}
	a := agent.New(cfg, agent.Options{})
	if err := a.Rollback(ctx, inv.Args[0]); err != nil {
		return fmt.Errorf("rollback failed: %w", err)
	}
	return nil
}

// recoverOpts is `recover`'s flags.
type recoverOpts struct {
	All bool `flag:"all" help:"recover every project in the config (for the boot-time unit)"`
}

// Validate requires exactly one of a project and --all.
func (o *recoverOpts) Validate(inv *invocation) error {
	if o.All == (len(inv.Args) == 1) {
		return errors.New("give a project or --all")
	}
	return nil
}

// cmdRecover resolves an interrupted deploy (or every project's, with
// --all) as ADR 0001 defines, without starting a new one. It fails only
// when something still needs an operator: a rollback that failed, or a
// project it couldn't get to.
func cmdRecover(ctx context.Context, inv *invocation, o *recoverOpts) error {
	cfg, err := loadConfig(inv.configPath())
	if err != nil {
		return err
	}
	names := inv.Args
	if o.All {
		names = nil
		for _, p := range cfg.Projects {
			names = append(names, p.Name)
		}
	} else if _, err := cfg.Project(names[0]); err != nil {
		return cli.UsageError(err)
	}
	a := agent.New(cfg, agent.Options{})
	var failed []string
	for _, name := range names {
		res := a.Do(ctx, agent.Request{Operation: agent.OpRecover, Project: name})
		switch rec := res.Recovered; {
		case rec != nil:
			fmt.Fprintf(inv.Stdout, "%s: the %s %s interrupted at %s ended %s\n", name, rec.Operation, rec.RequestID, rec.Phase, rec.Outcome)
		case res.Outcome == agent.OutcomeNothingToDo:
			fmt.Fprintf(inv.Stdout, "%s: nothing to recover\n", name)
		}
		if res.Outcome == agent.OutcomeRollbackFailed || res.Outcome == agent.OutcomeRefused || (res.Outcome == agent.OutcomeAborted && res.Recovered == nil) {
			fmt.Fprintf(inv.Stderr, "%s: %s\n", name, res.Error)
			failed = append(failed, name)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("recover: %v need attention", failed)
	}
	return nil
}

func cmdVersion(_ context.Context, inv *invocation, _ *noOpts) error {
	_, err := fmt.Fprintln(inv.Stdout, "j-cicd-agent", cli.Version(version))
	return err
}

// deployContext is the context for anything that changes what's running.
// The build host's ssh session can drop mid-deploy (network blip, its own
// timeout). Losing the terminal must not abandon a half-finished rollout:
// ignore SIGHUP, and SIGPIPE so writing progress to a closed connection
// doesn't kill the process before it can finish or roll back. Ctrl-C /
// SIGTERM still cancel, and cancellation itself triggers the rollback.
func deployContext() (context.Context, context.CancelFunc) {
	signal.Ignore(syscall.SIGHUP, syscall.SIGPIPE)
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

func cmdStatus(_ context.Context, inv *invocation, _ *noOpts) error {
	cfg, err := loadConfig(inv.configPath())
	if err != nil {
		return err
	}

	projects := cfg.Projects
	if len(inv.Args) == 1 {
		p, err := cfg.Project(inv.Args[0])
		if err != nil {
			return cli.UsageError(err)
		}
		projects = []agent.Project{*p}
	}

	w := tabwriter.NewWriter(inv.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "PROJECT\tCOMPONENT\tCURRENT\tPREVIOUS\tSINCE")
	var notes []string
	for _, p := range projects {
		st, err := agent.LoadState(cfg.StateDir, p.Name)
		if err != nil {
			return err
		}
		names := make([]string, 0, len(p.Services)+len(p.Files)+1)
		for _, s := range p.Services {
			names = append(names, s.Name)
		}
		for _, f := range p.Files {
			names = append(names, f.Name)
		}
		sort.Strings(names)
		if st.Components[agent.ComposeComponent] != nil {
			names = append(names, agent.ComposeComponent)
		}
		for _, name := range names {
			c := st.Components[name]
			if c == nil || c.Current == nil {
				fmt.Fprintf(w, "%s\t%s\t-\t-\tnever deployed\n", p.Name, name)
				continue
			}
			since := "-"
			if !c.Current.Since.IsZero() {
				since = c.Current.Since.Format("2006-01-02 15:04:05Z")
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", p.Name, name, release(c.Current), release(c.Previous), since)
		}
		if j := st.Journal; j != nil {
			notes = append(notes, journalNotes(cfg.StateDir, p.Name, j)...)
		}
		if l := st.Last; l != nil {
			line := fmt.Sprintf("%s: last %s %s", p.Name, l.Operation, l.Outcome)
			if !l.Finished.IsZero() {
				line += " at " + l.Finished.Format("2006-01-02 15:04:05Z")
			}
			if l.Error != "" {
				line += ": " + l.Error
			}
			notes = append(notes, line)
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	for _, n := range notes {
		fmt.Fprintln(inv.Stdout, n)
	}
	return nil
}

// journalNotes describes an unfinished operation: in progress (its lock
// is held), interrupted (it isn't), or stopped by a failed rollback.
func journalNotes(stateDir, project string, j *agent.Journal) []string {
	what := fmt.Sprintf("%s: %s %s", project, j.Operation, j.RequestID)
	busy, err := agent.InProgress(stateDir, project)
	var head string
	switch {
	case err != nil:
		head = fmt.Sprintf("%s at %s (can't tell whether it is still running: %v)", what, j.Phase, err)
	case busy:
		head = fmt.Sprintf("%s IN PROGRESS at %s (pid %d, started %s)", what, j.Phase, j.PID, j.Started.Format("2006-01-02 15:04:05Z"))
	case j.Phase == agent.PhaseRollbackFailed:
		head = fmt.Sprintf("%s ROLLBACK FAILED (failed at %s): %s", what, j.FailedPhase, j.RecoveryPlan())
	default:
		head = fmt.Sprintf("%s INTERRUPTED at %s (pid %d, started %s); the next deploy, rollback or `j-cicd-agent recover %s` resolves it: %s",
			what, j.Phase, j.PID, j.Started.Format("2006-01-02 15:04:05Z"), project, j.RecoveryPlan())
	}
	notes := []string{head}
	for _, c := range j.Changes {
		notes = append(notes, fmt.Sprintf("  %s: %s -> %s", c.Component, release(c.From), c.To.Label()))
	}
	if j.Error != "" {
		notes = append(notes, "  error: "+j.Error)
	}
	return notes
}

// release shows a recorded release as its tag (the commit, normally)
// plus the short digest that actually runs.
func release(r *agent.Release) string {
	if r == nil {
		return "-"
	}
	s := r.Label()
	if r.Origin == agent.OriginAdopted {
		s += " [adopted]"
	}
	return s
}
