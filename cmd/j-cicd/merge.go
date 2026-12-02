package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"j-cicd/internal/config"
	"j-cicd/internal/github"
	"j-cicd/internal/manager"
)

// cmdMerge is `merge`: test a pull request merged into its base with the
// project's steps, and merge it on GitHub only if they pass. --deploy then
// deploys the merge commit, the way `deploy` would.
func cmdMerge(args []string) error {
	fs := flag.NewFlagSet("merge", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to pipeline config (default: <project-dir>/"+config.DefaultFile+")")
	method := fs.String("method", github.MethodMerge, "how GitHub merges it: merge, squash or rebase")
	plan := fs.Bool("plan", false, "show the PR, the base commit, whether it merges cleanly and the steps that would run, without running or merging anything")
	deploy := fs.Bool("deploy", false, "after merging, deploy the merge commit (as `j-cicd deploy` does); needs branch: and deploy: in the config")
	deployDirty := fs.Bool("deploy-dirty", false, "with --deploy, allow deploying a build of uncommitted changes (only without branch:)")
	quiet := fs.Bool("quiet", false, "print nothing but the final status")
	verbose := fs.Bool("verbose", false, "stream every command's output (the default at a terminal)")
	fs.BoolVar(verbose, "v", false, "same as --verbose")
	asJSON := fs.Bool("json", false, "print the result as one JSON object on stdout (with --deploy, the deploy's)")
	brief := fs.Bool("brief", false, "print one line on stdout when it passes, or only the failure object when it doesn't")
	machine := hasJSONFlag(args) || hasBoolFlag(args, "brief")

	pos, err := parseFlagsOnly(fs, args, "[name|project-dir] <pr-number> [--plan] [--method merge|squash|rebase] [--deploy] [flags]", 1, 2)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return jsonFail(err, "", machine)
	}
	parsed := runArgs{configPath: *configPath, quiet: *quiet, verbose: *verbose, json: *asJSON, brief: *brief,
		push: true, deploy: true, deployDirty: *deployDirty}
	prArg := pos[len(pos)-1]
	if len(pos) == 2 {
		parsed.projectDir = pos[0]
	}
	number, err := strconv.Atoi(strings.TrimPrefix(prArg, "#"))
	if err != nil || number <= 0 {
		return jsonFail(usageError(fmt.Errorf("%q is not a pull request number", prArg)), "", machine)
	}
	if !github.ValidMethod(*method) {
		return jsonFail(usageError(fmt.Errorf("--method %q: use merge, squash or rebase", *method)), "", machine)
	}
	if *deployDirty && !*deploy {
		return jsonFail(usageError(errors.New("--deploy-dirty only applies with --deploy")), "", machine)
	}
	parsed.defaultPaths()

	st, err := openStore()
	if err != nil {
		return jsonFail(err, "", machine)
	}
	target, err := resolveRunTarget(st, parsed)
	if err != nil {
		return jsonFail(err, "", machine)
	}
	if *deploy {
		// Refuse now, not after the PR is already merged.
		cfg, err := config.Load(target.ConfigPath, "")
		if err != nil {
			return jsonFail(&exitError{code: exitConfig, err: fmt.Errorf("load config: %w", err)}, target.Name, machine)
		}
		switch {
		case cfg.Deploy == nil:
			return jsonFail(usageError(fmt.Errorf("--deploy: %s has no deploy: section", target.Name)), target.Name, machine)
		case cfg.Branch == "":
			return jsonFail(usageError(fmt.Errorf("--deploy needs branch: in %s's config, so the merge commit is what gets built", target.Name)), target.Name, machine)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *plan {
		return mergePlan(ctx, target, number, *method, *deploy, *asJSON)
	}

	opts := manager.Options{}
	opts.Echo, opts.Progress = outputMode(*quiet, *verbose, machine)
	run, err := manager.Merge(ctx, st, target, number, *method, opts)
	if err != nil && run.ID == "" {
		// Refused before anything ran: the PR, the remote or the config.
		var configErr *manager.ConfigError
		if errors.As(err, &configErr) {
			err = &exitError{code: exitConfig, err: err}
		}
		return jsonFail(err, "", machine)
	}
	if !*deploy || err != nil {
		return reportRun(run, err, "merge failed", *asJSON, *brief, target.Name)
	}

	// Merged: say so on stderr, and let the deploy's result be the one
	// stdout carries.
	if reportErr := reportRun(run, nil, "", false, false, target.Name); reportErr != nil {
		return reportErr
	}
	if run.PR.MergeCommit == "" {
		return fmt.Errorf("PR #%d is merged, but GitHub didn't report its merge commit, so nothing was deployed: run j-cicd deploy %s", number, target.Name)
	}
	if !*quiet {
		log.Printf("deploying merge commit %s", run.PR.MergeCommit)
	}
	parsed.commit = run.PR.MergeCommit
	if err := planAndDeploy(ctx, st, target, parsed); err != nil {
		return fmt.Errorf("PR #%d is merged, but the deploy didn't succeed: %w", number, err)
	}
	return nil
}

// mergePlan is `merge --plan`: what the merge would do, touching nothing.
// Exit 1 when it would be refused, like `run --plan`.
func mergePlan(ctx context.Context, target manager.Target, number int, method string, deploy, asJSON bool) error {
	plan, err := manager.PlanMerge(ctx, target, number, method, deploy, manager.Options{})
	if err != nil {
		if configErr := (*manager.ConfigError)(nil); errors.As(err, &configErr) {
			err = &exitError{code: exitConfig, err: err}
		}
		return jsonFail(err, "", asJSON)
	}
	if asJSON {
		if err := printJSON(plan); err != nil {
			return err
		}
	} else {
		fmt.Print(plan.Describe())
	}
	if len(plan.Problems) > 0 {
		return fmt.Errorf("this merge would be refused: %s", strings.Join(plan.Problems, "; "))
	}
	return nil
}
