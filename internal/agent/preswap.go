package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"j-cicd/internal/config"
)

// PreSwap is a command run inside the new image of one service, after
// pre_deploy and before any container is replaced — e.g. a database
// migration shipped in the image. The agent decides when it runs; what it
// does is the application's business. A non-zero exit or a timeout stops
// the deploy with nothing changed. It is never undone: a rollback puts
// images back, not whatever the command did.
type PreSwap struct {
	// Service is the compose service the command runs as, with the same
	// compose file, env file and environment as the deploy itself.
	Service string `yaml:"service"`
	// ImageFrom is the project service whose new image an untracked
	// Service runs in; Service's image: must use its image_var.
	ImageFrom string `yaml:"image_from,omitempty"`
	// Command is the command and its arguments, run as-is (no shell).
	Command []string `yaml:"command"`
	// Timeout bounds the command. Unset or 0, only the deploy's own
	// timeout does.
	Timeout *config.Duration `yaml:"timeout,omitempty"`
}

func (h *PreSwap) validate(p *Project) error {
	isProjectService := func(name string) bool {
		return slices.ContainsFunc(p.Services, func(s Service) bool { return s.Name == name })
	}
	switch {
	case h.Service == "":
		return errors.New("pre_swap.service is required")
	case h.borrowsImage() && isProjectService(h.Service):
		return fmt.Errorf("pre_swap.image_from %q: %s is one of the project's services: and runs in its own image; leave image_from out", h.ImageFrom, h.Service)
	case !isProjectService(h.imageService()) && h.ImageFrom == "":
		return fmt.Errorf("pre_swap.service %q is not one of the project's services:; set pre_swap.image_from to the one whose new image it runs in", h.Service)
	case !isProjectService(h.imageService()):
		return fmt.Errorf("pre_swap.image_from %q must be one of the project's services:", h.ImageFrom)
	case len(h.Command) == 0 || h.Command[0] == "":
		return errors.New("pre_swap.command is required")
	}
	return nil
}

func (h *PreSwap) imageService() string {
	if h.ImageFrom != "" {
		return h.ImageFrom
	}
	return h.Service
}

// borrowsImage reports whether Service runs in another service's image.
func (h *PreSwap) borrowsImage() bool { return h.imageService() != h.Service }

// PreSwapName names the pre_swap container if the plan runs one: the
// service whose image it runs in is among those about to change. Named,
// so it can be found and stopped if it has to be.
func (t *composeTarget) PreSwapName(p Plan) string {
	proj, err := t.projectFor(p.to())
	if err != nil || proj.PreSwap == nil {
		// An error stops the deploy when Apply hits it too.
		return ""
	}
	h := proj.PreSwap
	if _, ok := p.change(h.imageService()); !ok {
		t.a.log.Printf("pre_swap: skipped, %s is not changing", h.imageService())
		return ""
	}
	return t.proj.Name + "-pre-swap-" + t.a.now().UTC().Format("20060102-150405")
}

// PreSwap runs the project's pre_swap command as a one-off container of
// the new release, named name. Its output streams into the deploy's like
// any other command's.
func (t *composeTarget) PreSwap(ctx context.Context, p Plan, name string) error {
	if name == "" {
		return nil
	}
	rs := p.to()
	proj, err := t.projectFor(rs)
	if err != nil {
		return err
	}
	h := proj.PreSwap
	if h == nil {
		return nil
	}
	hctx, cancel := ctx, context.CancelFunc(func() {})
	if h.Timeout != nil && h.Timeout.Duration > 0 {
		hctx, cancel = context.WithTimeout(ctx, h.Timeout.Duration)
	}
	defer cancel()

	env := imageEnv(proj, rs)
	if h.borrowsImage() {
		if err := t.checkBorrowedImage(hctx, proj, env, rs[h.ImageFrom].Ref); err != nil {
			return err
		}
	}
	// --no-deps: like the deploy's `up`, never start or recreate anything
	// else (a dependency the new compose file changed, say). A database
	// that isn't running makes the command fail, which stops the deploy.
	// -T: there is no terminal on the other end of the ssh session.
	args := append([]string{"run", "--rm", "--no-deps", "-T", "--name", name, h.Service}, h.Command...)
	what := strings.Join(h.Command, " ")
	t.a.log.Printf("pre_swap: running %q in %s %s", what, h.Service, rs[h.imageService()].Label())
	err = t.a.compose(hctx, proj, env, args...)
	if err == nil {
		t.a.log.Printf("pre_swap: %q succeeded", what)
		return nil
	}
	if hctx.Err() != nil {
		t.a.stopPreSwap(context.WithoutCancel(ctx), name)
	}
	switch {
	case ctx.Err() != nil: // the whole deploy was cancelled or ran out of time
		return fmt.Errorf("%q: %w", what, ctx.Err())
	case hctx.Err() != nil:
		return fmt.Errorf("%q timed out after %s", what, h.Timeout.Duration)
	default:
		return fmt.Errorf("%q: %w", what, err)
	}
}

// checkBorrowedImage makes sure an untracked pre_swap service resolves to
// image_from's new image. Nothing else ties its image: to that image_var,
// and a fixed tag there would quietly run the command from an old image.
func (t *composeTarget) checkBorrowedImage(ctx context.Context, proj *Project, env []string, want string) error {
	h := proj.PreSwap
	out, err := t.a.composeOutput(ctx, proj, env, "config", "--format", "json", h.Service)
	if err != nil {
		return fmt.Errorf("checking pre_swap service %s in the compose file: %w", h.Service, err)
	}
	var cfg struct {
		Services map[string]struct {
			Image string `json:"image"`
		} `json:"services"`
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		return fmt.Errorf("checking pre_swap service %s: reading compose config: %w", h.Service, err)
	}
	svc, ok := cfg.Services[h.Service]
	switch {
	case !ok:
		return fmt.Errorf("pre_swap service %s is not in the compose file", h.Service)
	case svc.Image != want:
		return fmt.Errorf("pre_swap service %s would run image %q, not %s's new image %s: its image: must use %s's image_var",
			h.Service, svc.Image, h.ImageFrom, want, h.ImageFrom)
	}
	return nil
}

// preSwapStopGrace is how long a timed-out pre_swap command gets to exit
// after SIGTERM before it is killed.
const preSwapStopGrace = 30 * time.Second

// stopPreSwap stops a pre_swap container the deploy gave up on. Killing
// the compose client doesn't stop its container, so the command would
// otherwise carry on (and keep changing things) unobserved.
//
// SIGTERM first, with a grace period: SIGKILL alone isn't enough to stop
// the work. A database never hears about a client that died mid-statement
// until it next writes to the connection, so a killed migration keeps
// running in Postgres, holding its locks, until that statement ends. A
// command that handles SIGTERM can cancel the statement itself (pgx sends
// a cancel request when its context is cancelled). The container is
// removed by the daemon once stopped (run --rm), so rm -f is only the
// fallback if the stop fails.
func (a *Agent) stopPreSwap(ctx context.Context, name string) {
	ctx, cancel := context.WithTimeout(ctx, preSwapStopGrace+30*time.Second)
	defer cancel()
	a.log.Printf("pre_swap: stopping %s (SIGTERM, then SIGKILL after %s)", name, preSwapStopGrace)
	stopErr := a.runner.Run(ctx, "", "docker", "stop", "-t", fmt.Sprint(int(preSwapStopGrace.Seconds())), name)
	if stopErr == nil {
		return
	}
	if rmErr := a.runner.Run(ctx, "", "docker", "rm", "-f", name); rmErr != nil {
		a.log.Printf("warning: stopping pre_swap container %s: %v; removing it: %v (check `docker ps`)", name, stopErr, rmErr)
	}
}
