package pipeline

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"j-cicd/internal/config"
)

func commandConfig(t *testing.T, d *config.Deploy) *config.Config {
	t.Helper()
	return writeAndLoad(t, &config.Config{
		Name:   "site",
		Steps:  []config.Step{{Name: "test", Run: "make test"}},
		Images: []config.Image{{Name: "app", Repository: "ghcr.io/o/app"}},
		Deploy: d,
	}, rev)
}

func commandPipeline(runner *fakeRunner, o Options) *Pipeline {
	o.Runner, o.Logger, o.VerifyInterval = runner, log.New(io.Discard, "", 0), time.Millisecond
	if o.Revision == "" {
		o.Revision = rev
	}
	return New("/proj", o)
}

func TestCommandDeployRunsAfterThePushWithoutTheAgent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, rev) }))
	defer srv.Close()
	cfg := commandConfig(t, &config.Deploy{Run: "npx wrangler deploy", Dir: "worker",
		Verify: []config.Verify{{URL: srv.URL, ExpectBodyContains: config.RevisionPlaceholder}}})

	runner := &fakeRunner{}
	res, err := commandPipeline(runner, Options{Push: true, Deploy: true}).Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	last := runner.calls[len(runner.calls)-1]
	if last != "sh -c npx wrangler deploy" || runner.lastDir != "/proj/worker" {
		t.Errorf("last call = %q in %s, want the deploy command in /proj/worker", last, runner.lastDir)
	}
	if i := slices.IndexFunc(runner.calls, func(c string) bool { return strings.HasPrefix(c, "docker push") }); i < 0 || i > len(runner.calls)-2 {
		t.Errorf("calls = %v, want the images pushed before the deploy command", runner.calls)
	}
	for _, c := range runner.calls {
		if strings.HasPrefix(c, "ssh ") || strings.Contains(c, "j-cicd-agent") {
			t.Errorf("a command deploy reached for the agent: %q", c)
		}
	}
	if !res.Deployed || len(res.Verified) != 1 {
		t.Errorf("deployed = %v, verified = %v", res.Deployed, res.Verified)
	}
}

func TestCommandDeployFailureFailsTheDeployStage(t *testing.T) {
	cfg := commandConfig(t, &config.Deploy{Run: "npx wrangler deploy"})
	runner := &fakeRunner{failOn: "wrangler"}
	res, err := commandPipeline(runner, Options{Push: true, Deploy: true}).Run(context.Background(), cfg)
	var se *StageError
	if !errors.As(err, &se) || se.Kind != KindDeploy || se.Stage != config.CommandTarget {
		t.Fatalf("err = %v, want a failed deploy stage named %q", err, config.CommandTarget)
	}
	if !strings.Contains(err.Error(), "isn't rolled back automatically") || res.Deployed {
		t.Errorf("err = %v, deployed = %v", err, res.Deployed)
	}
}

func TestCommandDeployRefusesADirtyTree(t *testing.T) {
	cfg := commandConfig(t, &config.Deploy{Run: "make deploy"})
	runner := &fakeRunner{}
	_, err := commandPipeline(runner, Options{Push: true, Deploy: true, Revision: rev + "-dirty"}).Run(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "uncommitted changes") || len(runner.calls) != 0 {
		t.Errorf("err = %v, calls = %v; want a refusal before anything runs", err, runner.calls)
	}
}

// check and merge trials run only the steps: never the deploy command.
func TestCommandDeployNeverRunsWithStepsOnlyOrABuild(t *testing.T) {
	cfg := commandConfig(t, &config.Deploy{Run: "make deploy"})
	for name, o := range map[string]Options{
		"steps only": {Push: true, Deploy: true, StepsOnly: true},
		"build":      {Push: true},
	} {
		runner := &fakeRunner{}
		if _, err := commandPipeline(runner, o).Run(context.Background(), cfg); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if slices.Contains(runner.calls, "sh -c make deploy") {
			t.Errorf("%s ran the deploy command: %v", name, runner.calls)
		}
	}
}

func TestCommandRollback(t *testing.T) {
	cfg := commandConfig(t, &config.Deploy{Run: "make deploy", Dir: "worker", Rollback: "make rollback"})
	runner := &fakeRunner{}
	if err := commandPipeline(runner, Options{}).Rollback(context.Background(), cfg); err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if !slices.Equal(runner.calls, []string{"sh -c make rollback"}) || runner.lastDir != "/proj/worker" {
		t.Errorf("calls = %v in %s", runner.calls, runner.lastDir)
	}

	cfg = commandConfig(t, &config.Deploy{Run: "make deploy"})
	runner = &fakeRunner{}
	err := commandPipeline(runner, Options{}).Rollback(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "no rollback: command") || len(runner.calls) != 0 {
		t.Errorf("err = %v, calls = %v; want a refusal that names rollback:", err, runner.calls)
	}
}

func TestPlanCommandDeploy(t *testing.T) {
	cfg := commandConfig(t, &config.Deploy{Run: "make deploy", Dir: "worker", Rollback: "make rollback"})
	plan := commandPipeline(&fakeRunner{}, Options{Push: true, Deploy: true}).Plan(cfg)
	d := plan.Deploy
	if d == nil || d.Host != config.CommandTarget || d.Run != "make deploy" || d.Dir != "worker" || d.Rollback != "make rollback" || len(d.Images) != 0 {
		t.Errorf("plan.Deploy = %+v, problems %v", d, plan.Problems)
	}
}

// Only the steps go through the step shell: it keeps a repo's scripts in a
// sandbox, while a deploy needs the caller's own access.
func TestStepShellRunsTheSteps(t *testing.T) {
	t.Setenv(StepShellEnv, "/opt/sandbox")
	runner := &fakeRunner{}
	cfg := commandConfig(t, &config.Deploy{Run: "npx wrangler deploy"})
	if _, err := commandPipeline(runner, Options{Push: true, Deploy: true}).Run(context.Background(), cfg); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !slices.Contains(runner.calls, "/opt/sandbox -c make test") || !slices.Contains(runner.calls, "sh -c npx wrangler deploy") {
		t.Errorf("commands = %q", runner.calls)
	}
}
