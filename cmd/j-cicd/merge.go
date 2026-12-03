package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"

	"j-cicd/internal/cli"
	"j-cicd/internal/github"
	"j-cicd/internal/manager"
)

// mergeOpts is `merge`'s own flags, and the PR its Validate parsed.
type mergeOpts struct {
	Method      string `flag:"method" value:"merge|squash|rebase" help:"how GitHub merges it"`
	Deploy      bool   `flag:"deploy" help:"after merging, deploy the merge commit (as j-cicd deploy does); needs branch: and deploy: in the config"`
	DeployDirty bool   `flag:"deploy-dirty" help:"with --deploy, allow deploying a build of uncommitted changes (only without branch:)"`

	// dir is the project ("" for the current directory) and number the
	// pull request, from the positionals.
	dir    string
	number int
}

// Validate reads the positionals ([name|dir] <pr>) and checks the flags.
func (o *mergeOpts) Validate(inv *invocation) error {
	prArg := inv.Args[len(inv.Args)-1]
	if len(inv.Args) == 2 {
		o.dir = inv.Args[0]
	}
	number, err := strconv.Atoi(strings.TrimPrefix(prArg, "#"))
	if err != nil || number <= 0 {
		return fmt.Errorf("%q is not a pull request number", prArg)
	}
	o.number = number
	if !github.ValidMethod(o.Method) {
		return fmt.Errorf("--method %q: use merge, squash or rebase", o.Method)
	}
	if o.DeployDirty && !o.Deploy {
		return errors.New("--deploy-dirty only applies with --deploy")
	}
	return nil
}

// cmdMerge is `merge`: test a pull request merged into its base with the
// project's steps, and merge it on GitHub only if they pass. --deploy then
// deploys the merge commit, the way `deploy` would.
func cmdMerge(ctx context.Context, inv *invocation, o *mergeOpts) error {
	st, target, err := inv.resolve(o.dir)
	if err != nil {
		return err
	}
	if o.Deploy {
		// Refuse now, not after the PR is already merged.
		if err := manager.CheckMergeDeploy(ctx, target); err != nil {
			var configErr *manager.ConfigError
			if errors.As(err, &configErr) {
				err = &cli.ExitError{Code: cli.ExitConfig, Err: err}
			}
			return inv.fail(err, target.Name)
		}
	}

	if inv.plan.Plan {
		return mergePlan(ctx, inv, target, o)
	}

	opts := manager.Options{}
	opts.Echo, opts.Progress = inv.outputMode()
	run, err := manager.Merge(ctx, st, target, o.number, o.Method, opts)
	if err != nil && run.ID == "" {
		// Refused before anything ran: the PR, the remote or the config.
		var configErr *manager.ConfigError
		if errors.As(err, &configErr) {
			err = &cli.ExitError{Code: cli.ExitConfig, Err: err}
		}
		return inv.fail(err, "")
	}
	if !o.Deploy || err != nil {
		return reportRun(inv, run, err, "merge failed", target.Name)
	}

	// Merged: say so on stderr, and let the deploy's result be the one
	// stdout carries.
	logRun(run)
	if run.PR.MergeCommit == "" {
		return fmt.Errorf("PR #%d is merged, but GitHub didn't report its merge commit, so nothing was deployed: run j-cicd deploy %s", o.number, target.Name)
	}
	if !inv.output.Quiet {
		log.Printf("deploying merge commit %s", run.PR.MergeCommit)
	}
	deploy := runOpts{DeployDirty: o.DeployDirty, Commit: run.PR.MergeCommit}
	if err := planAndDeploy(ctx, inv, st, target, deploy); err != nil {
		return fmt.Errorf("PR #%d is merged, but the deploy didn't succeed: %w", o.number, err)
	}
	return nil
}

// mergePlan is `merge --plan`: what the merge would do, touching nothing.
// Exit 1 when it would be refused, like `run --plan`.
func mergePlan(ctx context.Context, inv *invocation, target manager.Target, o *mergeOpts) error {
	plan, err := manager.PlanMerge(ctx, target, o.number, o.Method, o.Deploy, manager.Options{})
	if err != nil {
		if configErr := (*manager.ConfigError)(nil); errors.As(err, &configErr) {
			err = &cli.ExitError{Code: cli.ExitConfig, Err: err}
		}
		return inv.failIf(inv.output.JSON, err, "")
	}
	if inv.output.JSON {
		if err := inv.printJSON(plan); err != nil {
			return err
		}
	} else {
		fmt.Fprint(inv.Stdout, plan.Describe())
	}
	if len(plan.Problems) > 0 {
		return fmt.Errorf("this merge would be refused: %s", strings.Join(plan.Problems, "; "))
	}
	return nil
}
