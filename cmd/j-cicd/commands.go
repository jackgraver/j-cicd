package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	cli "github.com/jackgraver/j-cli"
	"j-cicd/internal/config"
	"j-cicd/internal/detect"
	"j-cicd/internal/display"
	"j-cicd/internal/manager"
	"j-cicd/internal/report"
	"j-cicd/internal/store"
)

// version can be stamped at build time (-ldflags "-X main.version=v1.2");
// otherwise cli.Version falls back to the git revision Go recorded.
var version string

// targetArgs is where a command's project comes from: a registered name
// or a directory, and the config to load for it.
type targetArgs struct {
	projectDir string
	configPath string
}

// defaultPaths fills in the project dir and config path when they weren't
// given.
func (parsed *targetArgs) defaultPaths() {
	if parsed.projectDir == "" {
		// A --config with no project dir means "run that project": its
		// steps, step dirs, dockerfiles and build contexts all resolve
		// relative to the project the config lives in, not to wherever
		// j-cicd happens to be invoked from.
		if parsed.configPath != "" {
			parsed.projectDir = filepath.Dir(parsed.configPath)
		} else {
			parsed.projectDir = "."
		}
	}
	if parsed.configPath == "" {
		parsed.configPath = filepath.Join(parsed.projectDir, config.DefaultFile)
	}
}

// resolve finds the project a pipeline command acts on: its positional
// (dir, "" for the current directory) and --config.
func (inv *invocation) resolve(dir string) (*store.Store, manager.Target, error) {
	st, err := inv.store()
	if err != nil {
		return nil, manager.Target{}, inv.fail(err, "")
	}
	target, err := resolveRunTarget(st, inv.targetArgs(dir))
	if err != nil {
		return nil, manager.Target{}, inv.fail(err, "")
	}
	return st, target, nil
}

// firstArg is the command's only positional, or "" without one.
func (inv *invocation) firstArg() string {
	if len(inv.Args) == 0 {
		return ""
	}
	return inv.Args[0]
}

// buildOpts is `build`'s own flags.
type buildOpts struct {
	Push    bool `flag:"push" help:"push the built images to their registry (nothing is deployed; that is what deploy is for)"`
	NoReuse bool `flag:"no-reuse" help:"run every step, even one whose earlier pass on the same tree its reuse: would accept (its passes are still recorded)"`
}

// cmdBuild is `build`: the steps, then the images and artifacts, without
// deploying anything. A project with branch: builds that branch's latest
// commit, like a deploy would; without it, the directory as on disk.
func cmdBuild(ctx context.Context, inv *invocation, o *buildOpts) error {
	st, target, err := inv.resolve(inv.firstArg())
	if err != nil {
		return err
	}
	return runPipeline(ctx, inv, st, target, manager.Options{Push: o.Push, NoReuse: o.NoReuse}, "build failed")
}

// runPipeline runs (or with --plan, plans) one pipeline run of target and
// reports it.
func runPipeline(ctx context.Context, inv *invocation, st *store.Store, target manager.Target, opts manager.Options, failed string) error {
	if inv.plan.Plan {
		return cmdPlan(ctx, inv, st, target, opts)
	}
	opts.Echo, opts.Progress = inv.outputMode()
	run, err := manager.Run(ctx, st, target, opts)
	return reportRun(inv, run, err, failed, target.Name)
}

// checkOpts is `check`'s own flags.
type checkOpts struct {
	Ref     string `flag:"ref" value:"commit-ish" help:"check this commit (branch, PR head, SHA) in a clean checkout, with the config committed there, instead of the directory as it is on disk"`
	NoReuse bool   `flag:"no-reuse" help:"run every step, even one whose earlier pass on the same tree its reuse: would accept (its passes are still recorded)"`
}

// cmdCheck is `check`: the config's steps against the directory, or against
// a commit with --ref, and nothing else.
func cmdCheck(ctx context.Context, inv *invocation, o *checkOpts) error {
	st, target, err := inv.resolve(inv.firstArg())
	if err != nil {
		return err
	}
	if inv.plan.Plan {
		plan, err := manager.PlanCheck(ctx, st, target, o.Ref, o.NoReuse)
		if err != nil {
			return inv.planFailed(err, target.Name)
		}
		return inv.showPlan(plan, plan.Describe(), plan.Problems, "this check would fail")
	}
	opts := manager.Options{NoReuse: o.NoReuse}
	opts.Echo, opts.Progress = inv.outputMode()
	run, err := manager.Check(ctx, st, target, o.Ref, opts)
	return reportRun(inv, run, err, "check failed", target.Name)
}

// deployOpts is `deploy`'s own flags.
type deployOpts struct {
	Commit  string `flag:"commit" value:"rev" help:"deploy exactly this commit of the release branch (the revision --plan showed, or an earlier release) instead of its latest"`
	NoReuse bool   `flag:"no-reuse" help:"run every step, even one whose earlier pass on the same tree its reuse: would accept (its passes are still recorded)"`
}

// cmdDeploy is `deploy`: resolve the plan once, show its key lines, then run
// pinned to the planned commit, so what ships is what was just resolved
// without a second call and a copy-paste of the revision. --plan stops
// after the plan. It needs branch: in the config: a deploy is always a
// commit of the release branch, never the working tree.
func cmdDeploy(ctx context.Context, inv *invocation, o *deployOpts) error {
	st, target, err := inv.resolve(inv.firstArg())
	if err != nil {
		return err
	}
	if inv.plan.Plan {
		return cmdPlan(ctx, inv, st, target, deployOptions(o.Commit, o.NoReuse))
	}
	return planAndDeploy(ctx, inv, st, target, o.Commit, o.NoReuse)
}

// deployOptions are the manager options of a deploy of commit ("" for the
// release branch's latest).
func deployOptions(commit string, noReuse bool) manager.Options {
	return manager.Options{Push: true, Deploy: true, Commit: commit, NoReuse: noReuse}
}

// planAndDeploy is deploy once its target is resolved: plan (pinned to
// commit, if set), refuse what the plan says would fail, then run pinned
// to the planned commit.
func planAndDeploy(ctx context.Context, inv *invocation, st *store.Store, target manager.Target, commit string, noReuse bool) error {
	opts := deployOptions(commit, noReuse)
	plan, err := manager.MakePlan(ctx, st, target, opts)
	if err != nil {
		if configErr := (*manager.ConfigError)(nil); errors.As(err, &configErr) {
			err = &cli.ExitError{Code: cli.ExitConfig, Err: err}
		}
		return inv.fail(err, target.Name)
	}
	if plan.Deploy == nil && len(plan.Problems) == 0 {
		return inv.fail(cli.UsageError(fmt.Errorf("%s has no deploy: section, so there is nothing to deploy (build --push publishes its images)", target.Name)), target.Name)
	}
	if len(plan.Problems) > 0 {
		log.Print(plan.Describe())
		return inv.fail(fmt.Errorf("%w: this deploy would fail: %s", manager.ErrRefused, strings.Join(plan.Problems, "; ")), target.Name)
	}
	if !inv.output.Quiet {
		log.Print(plan.Summary())
	}
	opts.Commit = plan.Revision
	return runPipeline(ctx, inv, st, target, opts, "deploy failed")
}

// cmdPlan is --plan of build and deploy: report what the run would do,
// touching nothing.
func cmdPlan(ctx context.Context, inv *invocation, st *store.Store, target manager.Target, opts manager.Options) error {
	plan, err := manager.MakePlan(ctx, st, target, opts)
	if err != nil {
		return inv.planFailed(err, target.Name)
	}
	return inv.showPlan(plan, plan.Describe(), plan.Problems, "this run would fail")
}

// planFailed reports a plan that couldn't be made: exit 3 for a config
// that doesn't load.
func (inv *invocation) planFailed(err error, project string) error {
	if configErr := (*manager.ConfigError)(nil); errors.As(err, &configErr) {
		err = &cli.ExitError{Code: cli.ExitConfig, Err: err}
	}
	return inv.failIf(inv.json(), err, project)
}

// showPlan prints a --plan: plan as JSON, or its description as text.
// Its problems fail the command with exit 1, as the command itself would.
func (inv *invocation) showPlan(plan any, description string, problems []string, would string) error {
	if inv.json() {
		if err := inv.printJSON(plan); err != nil {
			return err
		}
	} else {
		fmt.Fprint(inv.Stdout, description)
	}
	if len(problems) > 0 {
		return fmt.Errorf("%s: %s", would, strings.Join(problems, "; "))
	}
	return nil
}

func cmdRollback(ctx context.Context, inv *invocation, _ *noOpts) error {
	st, target, err := inv.resolve(inv.firstArg())
	if err != nil {
		return err
	}
	if inv.plan.Plan {
		plan, err := manager.PlanRollback(ctx, st, target, manager.Options{})
		if err != nil {
			return inv.planFailed(err, target.Name)
		}
		return inv.showPlan(plan, plan.Describe(), plan.Problems, "this rollback would fail")
	}
	// Ctrl-C cancels it like a run; the agent then puts back what was
	// running before the rollback started.
	opts := manager.Options{}
	opts.Echo, opts.Progress = inv.outputMode()
	run, err := manager.Rollback(ctx, st, target, opts)
	return reportRun(inv, run, err, "rollback failed", target.Name)
}

// reportRun says how a recorded run ended and maps its error to an exit
// code. The prose goes to stderr; with -o json the result is also printed
// to stdout as JSON, even when the run failed, so a script always has one
// object to parse (and the exit status to go with it).
func reportRun(inv *invocation, run store.Run, err error, failed string, project string) error {
	logRun(run)

	var result error
	if err != nil {
		switch configErr := (*manager.ConfigError)(nil); {
		case errors.As(err, &configErr):
			result = &cli.ExitError{Code: cli.ExitConfig, Err: err}
		case errors.Is(err, manager.ErrBusy):
			result = err
		default:
			result = fmt.Errorf("%s: %w", failed, err)
		}
	}

	if inv.machine() {
		var out any
		if run.ID != "" && inv.brief() && result == nil {
			// One line, not JSON: the whole success report.
			fmt.Fprintln(inv.Stdout, report.BriefLine(run))
			return nil
		} else if run.ID != "" && inv.brief() {
			out = report.BriefFailureOf(run, cli.ExitCode(result))
		} else if run.ID != "" {
			out = report.ResultOf(run, cli.ExitCode(result))
		} else {
			// Nothing was recorded (config didn't load, project busy):
			// still one object, saying why.
			out = report.ErrorOf(result, cli.ExitCode(result), project)
		}
		if jsonErr := inv.printJSON(out); jsonErr != nil && result == nil {
			result = jsonErr
		}
	}
	return result
}

// logRun says on stderr how a finished run ended: its id, status, commit
// and what it built, pushed, merged, deployed and verified.
func logRun(run store.Run) {
	if run.ID == "" || !run.Status.Done() {
		return
	}
	line := fmt.Sprintf("run %s %s after %s", run.ID, run.Status, display.Duration(run.Duration()))
	if run.Revision != "" {
		line += ", commit " + run.Revision
	}
	log.Printf("%s (output: j-cicd logs %s)", line, run.ID)
	for _, st := range run.Stages {
		if st.ReusedFrom != "" {
			log.Printf("  reused %s: passed in run %s on the same tree, so it didn't run", st.Name, st.ReusedFrom)
		}
	}
	for _, img := range run.Images {
		ref := img.Repository + ":" + strings.Join(img.Tags, ",")
		if img.Digest != "" {
			ref = img.Repository + "@" + img.Digest
		}
		log.Printf("  pushed %s: %s", img.Name, ref)
	}
	for _, a := range run.Artifacts {
		log.Printf("  built %s: %s (sha256:%s)", a.Name, a.Path, a.SHA256[:min(12, len(a.SHA256))])
	}
	if pr := run.PR; pr != nil {
		if pr.Merged {
			log.Printf("  merged PR #%d into %s (%s): %s", pr.Number, pr.Base, pr.Method, pr.MergeCommit)
		} else {
			log.Printf("  PR #%d was not merged", pr.Number)
		}
	}
	if run.Deployed {
		if run.DeployHost == config.CommandTarget {
			log.Printf("  deployed by its deploy command")
		} else {
			log.Printf("  deployed to %s", run.DeployHost)
		}
	}
	for _, v := range run.Verified {
		log.Printf("  verified %s (%d attempt(s), %.1fs)", v.URL, v.Attempts, v.Seconds)
	}
	if f := run.Failure; f != nil {
		line := "  failure: kind=" + f.Kind
		if f.Stage != "" {
			line += " stage=" + report.ShellQuote(f.Stage)
		}
		if f.ExitCode != nil {
			line += fmt.Sprintf(" exit=%d", *f.ExitCode)
		}
		if f.TimedOut {
			line += " timed_out=true"
		}
		log.Print(line)
	}
}

// resolveRunTarget decides what `j-cicd build <x>` (or any command taking
// [name|dir]) means. A bare word that
// names a registered project runs that project; anything that looks like a
// path (or names no project) is a project directory, as before. A
// directory that is itself registered is recorded under its registered
// name, so `cd proj && j-cicd build` and `j-cicd build proj` share a history.
func resolveRunTarget(st *store.Store, parsed targetArgs) (manager.Target, error) {
	arg := parsed.projectDir
	explicitConfig := parsed.configPath != filepath.Join(parsed.projectDir, config.DefaultFile)

	if looksLikeName(arg) {
		p, err := st.Project(arg)
		switch {
		case err == nil && explicitConfig:
			return manager.Target{}, cli.UsageError(fmt.Errorf("--config can't be used with a registered project (%q); it already has one", arg))
		case err == nil:
			return manager.TargetFor(p), nil
		case !errors.Is(err, store.ErrNotFound):
			return manager.Target{}, err
		}
		if _, statErr := os.Stat(arg); statErr != nil {
			return manager.Target{}, &cli.ExitError{Code: cli.ExitConfig, Err: fmt.Errorf("%w %q (see j-cicd list)", report.ErrNoProject, arg)}
		}
	}

	// A directory that isn't a pipeline at all is a typo, not a run worth
	// recording in history.
	if _, err := os.Stat(parsed.configPath); err != nil {
		return manager.Target{}, &cli.ExitError{Code: cli.ExitConfig, Err: fmt.Errorf("load config: %w", err)}
	}
	if !explicitConfig {
		if p, ok, err := st.ProjectByDir(arg); err != nil {
			return manager.Target{}, err
		} else if ok {
			return manager.TargetFor(p), nil
		}
	}
	abs, err := filepath.Abs(arg)
	if err != nil {
		return manager.Target{}, err
	}
	return manager.Target{Name: nameFromDir(abs), Dir: arg, ConfigPath: parsed.configPath}, nil
}

// looksLikeName reports whether a run argument could be a project name
// rather than a path.
func looksLikeName(arg string) bool {
	return arg != "" && !strings.ContainsAny(arg, `/\`) && store.ValidName(arg) == nil
}

// nameFromDir derives a project name from a directory, for runs of
// unregistered directories and as the default for `j-cicd add`.
func nameFromDir(dir string) string {
	name := strings.Map(func(r rune) rune {
		if r == '.' || r == '_' || r == '-' || ('a' <= r && r <= 'z') || ('A' <= r && r <= 'Z') || ('0' <= r && r <= '9') {
			return r
		}
		return '-'
	}, filepath.Base(dir))
	name = strings.TrimLeft(name, ".-")
	if name == "" {
		return "project"
	}
	return name
}

func openStore() (*store.Store, error) {
	root, err := store.DefaultRoot()
	if err != nil {
		return nil, err
	}
	return store.Open(root)
}

// initOpts is `init`'s flags.
type initOpts struct {
	Name  string `flag:"name" help:"project name to write into the config (default: directory name)"`
	Force bool   `flag:"force" help:"overwrite an existing config file"`
}

func cmdInit(_ context.Context, inv *invocation, o *initOpts) error {
	dir := inv.firstArg()
	if dir == "" {
		dir = "."
	}
	res, err := detect.WriteStarterConfig(dir, o.Name, o.Force)
	if err != nil {
		return fmt.Errorf("init: %w", err)
	}

	// Reporting happens here rather than inside detect, so everything
	// j-cicd says goes through one logger on one stream.
	log.Printf("wrote %s", res.Path)
	if len(res.Dockerfiles) == 0 {
		log.Printf("no Dockerfile found — add an images: entry by hand once you have one")
	} else {
		log.Printf("found %d Dockerfile(s): %v", len(res.Dockerfiles), res.Dockerfiles)
	}
	if !res.GitHubRemote {
		log.Printf("no GitHub remote detected — repository: in the generated config is a placeholder, edit it before running with push")
	}
	return nil
}

func cmdVersion(_ context.Context, inv *invocation, _ *noOpts) error {
	_, err := fmt.Fprintln(inv.Stdout, "j-cicd", cli.Version(version))
	return err
}
