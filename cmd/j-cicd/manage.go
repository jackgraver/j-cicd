package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"text/tabwriter"
	"time"

	cli "github.com/jackgraver/j-cli"
	"j-cicd/internal/config"
	"j-cicd/internal/display"
	"j-cicd/internal/manager"
	"j-cicd/internal/report"
	"j-cicd/internal/runlog"
	"j-cicd/internal/store"
	"j-cicd/internal/tui"
)

// addOpts is `add`'s own flags.
type addOpts struct {
	Name string `flag:"name" value:"n" help:"name to register the project under (default: the config's name)"`
}

func cmdAdd(_ context.Context, inv *invocation, o *addOpts) error {
	dir := inv.firstArg()
	if dir == "" {
		dir = "."
	}
	configPath := inv.config.Config
	cfgPath := configPath
	if cfgPath == "" {
		cfgPath = filepath.Join(dir, config.DefaultFile)
	}

	// Registering something that can't run would only fail later, on the
	// first run; better to say so now.
	cfg, err := config.Load(cfgPath, "")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && configPath == "" {
			return &cli.ExitError{Code: cli.ExitConfig, Err: fmt.Errorf("%w\n(create one with: j-cicd init %s)", err, dir)}
		}
		return &cli.ExitError{Code: cli.ExitConfig, Err: err}
	}

	projectName := o.Name
	if projectName == "" {
		projectName = nameFromDir(cfg.Name)
	}
	st, err := inv.store()
	if err != nil {
		return err
	}
	p, err := st.AddProject(store.Project{Name: projectName, Dir: dir, Config: configPath})
	if err != nil {
		return err
	}
	log.Printf("registered %q (%s)", p.Name, p.Dir)
	log.Printf("build it from anywhere with: j-cicd build %s", p.Name)
	return nil
}

func cmdRemove(_ context.Context, inv *invocation, _ *noOpts) error {
	st, err := inv.store()
	if err != nil {
		return err
	}
	name := inv.Args[0]
	if err := st.RemoveProject(name); err != nil {
		return err
	}
	log.Printf("unregistered %q (its run history is kept; files on disk are untouched)", name)
	return nil
}

// dataJSON reports whether -o of a command that prints data rather than a
// run's result (list, history) asked for JSON rather than a table,
// refusing a format those don't have.
func dataJSON(output string) (bool, error) {
	switch output {
	case outputText:
		return false, nil
	case outputJSON:
		return true, nil
	}
	return false, fmt.Errorf("-o %q: use text or json", output)
}

// listOpts is `list`'s flags.
type listOpts struct {
	Output string `flag:"o" value:"text|json" help:"print a table (text) or the projects as a JSON array (json) on stdout"`
}

// Validate checks -o.
func (o *listOpts) Validate(*invocation) error {
	_, err := dataJSON(o.Output)
	return err
}

func cmdList(_ context.Context, inv *invocation, o *listOpts) error {
	st, err := inv.store()
	if err != nil {
		return err
	}
	projects, err := st.Projects()
	if err != nil {
		return err
	}
	last, err := st.LastRuns()
	if err != nil {
		return err
	}
	if asJSON, _ := dataJSON(o.Output); asJSON {
		type jsonProject struct {
			Name    string      `json:"name"`
			Dir     string      `json:"dir"`
			Config  string      `json:"config,omitempty"`
			LastRun *report.Run `json:"last_run"`
		}
		out := make([]jsonProject, 0, len(projects))
		for _, p := range projects {
			jp := jsonProject{Name: p.Name, Dir: p.Dir, Config: p.Config}
			if r, ok := last[p.Name]; ok {
				jr := report.RunOf(r)
				jp.LastRun = &jr
			}
			out = append(out, jp)
		}
		return inv.printJSON(out)
	}
	if len(projects) == 0 {
		log.Printf("no projects registered yet — add one with: j-cicd add <project-dir>")
		return nil
	}

	now := time.Now()
	tw := tabwriter.NewWriter(inv.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tLAST RUN\tSTATUS\tDIR")
	for _, p := range projects {
		when, status := "never", "-"
		if r, ok := last[p.Name]; ok {
			when = display.Ago(r.StartedAt, now)
			status = display.Symbol(r.Status) + " " + string(r.Status)
		}
		dir := p.Dir
		if p.Config != "" {
			dir += " (config: " + p.Config + ")"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", p.Name, when, status, dir)
	}
	return tw.Flush()
}

// historyOpts is `history`'s flags.
type historyOpts struct {
	Limit  int    `flag:"n" value:"count" help:"show at most this many runs (0 for all)"`
	Checks bool   `flag:"checks" help:"include check runs, which are left out by default so the latest run is the latest release"`
	Output string `flag:"o" value:"text|json" help:"print a table (text) or the runs as a JSON array, newest first (json), on stdout"`
}

// Validate checks -o.
func (o *historyOpts) Validate(*invocation) error {
	_, err := dataJSON(o.Output)
	return err
}

func cmdHistory(_ context.Context, inv *invocation, o *historyOpts) error {
	st, err := inv.store()
	if err != nil {
		return err
	}
	runs, err := projectRuns(st, inv.firstArg())
	if err != nil {
		return err
	}
	if !o.Checks {
		runs = slices.DeleteFunc(runs, func(r store.Run) bool { return r.Kind == store.KindCheck })
	}
	if o.Limit > 0 && len(runs) > o.Limit {
		runs = runs[:o.Limit]
	}
	if asJSON, _ := dataJSON(o.Output); asJSON {
		return inv.printJSON(report.RunsOf(runs))
	}
	if len(runs) == 0 {
		log.Printf("no runs recorded yet")
		return nil
	}

	now := time.Now()
	tw := tabwriter.NewWriter(inv.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "RUN\tPROJECT\tSTATUS\tSTARTED\tTOOK\tREVISION\tMODE\tERROR")
	for _, r := range runs {
		fmt.Fprintf(tw, "%s\t%s\t%s %s\t%s\t%s\t%s\t%s\t%s\n",
			r.ID, r.Project, display.Symbol(r.Status), r.Status,
			display.Ago(r.StartedAt, now), display.Duration(r.Duration()),
			display.Revision(r), display.Mode(r), display.FirstLine(r.Error))
	}
	return tw.Flush()
}

// projectRuns returns the recorded runs of the project ref names, by name or
// by directory ("" for every project), newest first. Unlike resolveRunTarget
// it needs neither a registration nor a config on disk, so the runs of a
// removed project or a deleted worktree can still be found.
func projectRuns(st *store.Store, ref string) ([]store.Run, error) {
	if ref == "" {
		return st.Runs("", 0)
	}
	if looksLikeName(ref) {
		runs, err := st.Runs(ref, 0)
		if err != nil || len(runs) > 0 {
			return runs, err
		}
		if _, err := st.Project(ref); !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
	}

	p, registered, err := st.ProjectByDir(ref)
	if err != nil {
		return nil, err
	}
	if registered {
		return st.Runs(p.Name, 0)
	}
	abs, err := filepath.Abs(ref)
	if err != nil {
		return nil, err
	}
	runs, err := st.Runs(nameFromDir(abs), 0)
	if err != nil {
		return nil, err
	}
	// An unrelated project can share the directory's base name, and cancel
	// must not stop that one's run.
	return slices.DeleteFunc(runs, func(r store.Run) bool { return r.Dir != abs }), nil
}

// findRun resolves a run ID, or a project (as projectRuns takes it) meaning
// its latest run (not counting checks and merges, unless it has nothing else).
func findRun(st *store.Store, ref string) (store.Run, error) {
	r, err := st.GetRun(ref)
	if !errors.Is(err, store.ErrNotFound) {
		return r, err
	}
	runs, err := projectRuns(st, ref)
	if err != nil {
		return store.Run{}, err
	}
	if len(runs) == 0 {
		return store.Run{}, fmt.Errorf("no recorded runs for run id, project or directory %q (see j-cicd history)", ref)
	}
	// A name means the latest release run; a check or merge is reached by
	// its id.
	for _, r := range runs {
		if !store.SideRun(r.Kind) {
			return r, nil
		}
	}
	return runs[0], nil
}

// logsOpts is `logs`'s flags, and the --grep its Validate compiled.
type logsOpts struct {
	Follow  bool   `flag:"f" help:"keep printing output until the run finishes (raw, unfiltered)"`
	Tail    int    `flag:"tail" value:"N" help:"print only the last N lines (0 for all)"`
	Stage   string `flag:"stage" value:"s" help:"print only this stage's output, by name (test) or kind and name (\"step test\", \"build app\")"`
	Grep    string `flag:"grep" value:"re" help:"print only lines matching this regular expression"`
	Context int    `flag:"C" value:"N" help:"with --grep, lines of context around each match"`
	Raw     bool   `flag:"raw" help:"print the log exactly as recorded; otherwise colour codes and progress-bar redraws are stripped when stdout isn't a terminal"`

	grep *regexp.Regexp
}

// Validate compiles --grep and refuses filters on a followed log.
func (o *logsOpts) Validate(*invocation) error {
	if o.Grep != "" {
		var err error
		if o.grep, err = regexp.Compile(o.Grep); err != nil {
			return fmt.Errorf("--grep: %w", err)
		}
	}
	if o.Follow && (o.Stage != "" || o.grep != nil) {
		return errors.New("-f can't be combined with --stage or --grep")
	}
	return nil
}

func cmdLogs(_ context.Context, inv *invocation, o *logsOpts) error {
	filter := runlog.Filter{Plain: !isTerminal(os.Stdout) && !o.Raw, Stage: o.Stage, Tail: o.Tail, Context: o.Context, Grep: o.grep}
	st, err := inv.store()
	if err != nil {
		return err
	}
	r, err := findRun(st, inv.Args[0])
	if err != nil {
		return err
	}
	f, err := os.Open(st.LogPath(r.ID))
	if err != nil {
		return err
	}
	defer f.Close()

	if !o.Follow {
		data, err := io.ReadAll(f)
		if err != nil {
			return err
		}
		out, err := filter.Apply(data)
		if err != nil {
			return err
		}
		_, err = inv.Stdout.Write(out)
		return err
	}

	for {
		if _, err := io.Copy(inv.Stdout, f); err != nil {
			return err
		}
		if r.Status.Done() {
			break
		}
		time.Sleep(500 * time.Millisecond)
		if r, err = st.GetRun(r.ID); err != nil {
			return err
		}
	}
	// One last copy: the run may have written its final lines between the
	// previous copy and being seen as done.
	if _, err := io.Copy(inv.Stdout, f); err != nil {
		return err
	}
	log.Printf("run %s %s", r.ID, r.Status)
	return nil
}

func cmdCancel(_ context.Context, inv *invocation, _ *noOpts) error {
	st, err := inv.store()
	if err != nil {
		return err
	}
	r, err := findRun(st, inv.Args[0])
	if err != nil {
		return err
	}
	if err := manager.Cancel(r); err != nil {
		return err
	}
	log.Printf("asked run %s of %s to stop", r.ID, r.Project)
	return nil
}

func cmdUI(_ context.Context, inv *invocation, _ *noOpts) error {
	st, err := inv.store()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locating the j-cicd binary to launch runs with: %w", err)
	}
	return tui.Run(tui.Options{
		Store:   st,
		Version: version,
		// Each run is its own j-cicd process, detached from the
		// dashboard, so quitting the dashboard leaves builds running.
		Launch: func(project string, push bool) error {
			args, err := launchArgs(st, project, push)
			if err != nil {
				return err
			}
			return manager.Launch(st, exe, args...)
		},
		Rollback: func(project string) error {
			return manager.Launch(st, exe, "rollback", "-q", project)
		},
	})
}

// launchArgs is the command line of a dashboard run of project: a release
// (deploy, or build --push for a project with no deploy: section to ship
// it with) or, without push, a build that publishes nothing. A deploy that
// would be refused for want of branch: is refused here, where the
// dashboard can show why, rather than in a background process.
func launchArgs(st *store.Store, project string, push bool) ([]string, error) {
	if !push {
		return []string{"build", "-q", project}, nil
	}
	// The config as on disk decides; one that doesn't load is left to the
	// deploy to report.
	if p, err := st.Project(project); err == nil {
		if cfg, err := config.Load(p.ConfigPath(), ""); err == nil {
			switch {
			case cfg.Deploy == nil:
				return []string{"build", "-q", "--push", project}, nil
			case cfg.Branch == "":
				return nil, fmt.Errorf("%s: %w (b builds the working tree)", project, manager.ErrNoBranch)
			}
		}
	}
	return []string{"deploy", "-q", project}, nil
}

// isTerminal reports whether f is an interactive terminal.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
