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
