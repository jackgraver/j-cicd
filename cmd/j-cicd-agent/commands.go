package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"text/tabwriter"

	"j-cicd/internal/agent"
	"j-cicd/internal/cli"
	"j-cicd/internal/protocol"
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

func cmdDeploy(ctx context.Context, inv *invocation, _ *noOpts) error {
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
		// By hand, files are deployed from the agent's store: j-cicd
		// sends new ones in a request bundle.
		err = a.DeployFiles(ctx, proj.Name, refs, "", nil)
	} else {
		err = a.Deploy(ctx, proj.Name, refs, nil)
	}
	if err != nil {
		return fmt.Errorf("deploy failed: %w", err)
	}
	return nil
}

// cmdRequest carries out the request bundle on stdin: what j-cicd sends
// for every deploy and rollback.
func cmdRequest(ctx context.Context, inv *invocation, _ *noOpts) error {
	b, err := protocol.ReadBundle(os.Stdin)
	if err != nil {
		return cli.UsageError(fmt.Errorf("refused the request: %w", err))
	}
	cfg, err := loadConfig(inv.configPath())
	if err != nil {
		return err
	}
	a := agent.New(cfg, agent.Options{})
	if err := a.Do(ctx, b); err != nil {
		return fmt.Errorf("%s failed: %w", b.Request().Operation, err)
	}
	return nil
}

// cmdCancel stops a request in progress, which rolls it back: what j-cicd
// sends over a second connection when a deploying run is cancelled.
func cmdCancel(_ context.Context, inv *invocation, _ *noOpts) error {
	cfg, err := loadConfig(inv.configPath())
	if err != nil {
		return err
	}
	project, id := inv.Args[0], inv.Args[1]
	running, err := agent.New(cfg, agent.Options{}).Cancel(project, id)
	if err != nil {
		return err
	}
	if running {
		fmt.Fprintf(inv.Stderr, "asked request %s of %s to stop; it rolls back what it changed\n", id, project)
	} else {
		fmt.Fprintf(inv.Stderr, "request %s of %s is not running (it may have finished)\n", id, project)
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
	fmt.Fprintln(w, "PROJECT\tSERVICE/FILE\tCURRENT\tPREVIOUS\tLAST DEPLOY\tLAST RESULT")
	for _, p := range projects {
		st, err := agent.LoadState(cfg.StateDir, p.Name)
		if err != nil {
			return err
		}
		names := make([]string, 0, len(p.Services)+len(p.Files))
		for _, s := range p.Services {
			names = append(names, s.Name)
		}
		for _, f := range p.Files {
			names = append(names, f.Name)
		}
		sort.Strings(names)
		for _, name := range names {
			ss := st.Services[name]
			if ss == nil {
				fmt.Fprintf(w, "%s\t%s\t-\t-\t-\tnever deployed\n", p.Name, name)
				continue
			}
			last := "-"
			if !ss.LastDeploy.IsZero() {
				last = ss.LastDeploy.Format("2006-01-02 15:04:05Z")
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", p.Name, name, release(ss.CurrentTag, ss.Current), release(ss.PreviousTag, ss.Previous), last, orDash(ss.LastResult))
		}
		if c := st.Compose; c != nil {
			fmt.Fprintf(w, "%s\t(compose file)\t%s\t%s\t%s\t\n", p.Name, composeLabel(c.Current), composeLabel(c.Previous), c.CurrentSince.Format("2006-01-02 15:04:05Z"))
		}
	}
	return w.Flush()
}

// composeLabel names a release's compose file by a short content hash.
func composeLabel(hash string) string {
	if hash == "" {
		return "configured"
	}
	return "sha256:" + hash[:min(12, len(hash))]
}

// release shows a recorded release as its tag (the commit, normally)
// plus the short digest that actually runs.
func release(tag, digest string) string {
	switch {
	case digest == "":
		return "-"
	case tag == "":
		return agent.ShortDigest(digest)
	default:
		return tag + " (" + agent.ShortDigest(digest) + ")"
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
