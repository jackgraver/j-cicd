package agent

import (
	"context"
	"log"
	"os"
	"time"

	"j-cicd/internal/execx"
)

// Options configure an Agent.
type Options struct {
	// Runner executes docker commands. Nil means execx.ExecRunner —
	// tests substitute a fake.
	Runner execx.CommandRunner
	// Logger receives progress output. Nil means the standard logger.
	Logger *log.Logger
}

// Agent deploys releases for the projects in its config.
type Agent struct {
	cfg          *Config
	runner       execx.CommandRunner
	log          *log.Logger
	pollInterval time.Duration
	now          func() time.Time
	// isRoot reports whether the agent runs as root (systemd restarts
	// then need no sudo). Tests replace it.
	isRoot func() bool

	// lock takes a project's deploy lock; fs reads and writes state
	// files. Tests replace both to model crashes (see engine_test.go).
	lock lockFunc
	fs   fileSystem
	// point, if set, is called at every crash point (engine.point).
	point func(name string)
	// newTarget, if set, makes a project's Target instead of the real
	// compose or files one.
	newTarget func(*Project) Target
}

// New returns an Agent for cfg.
func New(cfg *Config, opts Options) *Agent {
	a := &Agent{
		cfg:          cfg,
		runner:       opts.Runner,
		log:          opts.Logger,
		pollInterval: 2 * time.Second,
		now:          time.Now,
		isRoot:       func() bool { return os.Geteuid() == 0 },
		lock:         lockFile,
		fs:           osFS{},
	}
	if a.runner == nil {
		a.runner = execx.ExecRunner{}
	}
	if a.log == nil {
		a.log = log.Default()
	}
	return a
}

// Deploy rolls out refs (repo:tag, normally the per-commit tag j-cicd just
// pushed, or repo@sha256:...) for the named project: pull them, pin each
// to the digest it resolved to, recreate only the services whose digest
// changed, wait for them to report healthy, and roll back to the last
// healthy release if they don't. Any outcome other than "new release is
// healthy" is an error, so the build host's run fails too.
//
// compose, if not nil, is the compose file that goes with this release
// (sent by the build host from the commit it built). It is stored, used
// for this and later deploys, and restored by a rollback. Nil keeps
// whichever compose file is in use.
func (a *Agent) Deploy(ctx context.Context, projectName string, refs []string, compose []byte) error {
	return a.Do(ctx, Request{Operation: OpDeploy, Project: projectName, Images: refs, Compose: compose}).Err
}

// Rollback reverts the most recent committed deploy (or rollback) of the
// project: each component it changed goes back to the release it
// replaced, through the same staging, pre_deploy, swap and health check as
// any deploy (and the same automatic rollback if that fails). Components
// it didn't touch stay as they are. Running it again undoes it.
//
// Only images, the compose file and files are rolled back. Whatever the
// replaced release did to its database stays done.
func (a *Agent) Rollback(ctx context.Context, projectName string) error {
	proj, err := a.cfg.Project(projectName)
	if err != nil {
		return err
	}
	if proj.IsFiles() {
		return a.rollbackFiles(ctx, proj)
	}
	return a.Do(ctx, Request{Operation: OpRollback, Project: projectName}).Err
}
