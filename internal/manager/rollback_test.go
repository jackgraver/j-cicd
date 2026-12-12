package manager

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"j-cicd/internal/protocol"
	"j-cicd/internal/store"
)

const deployConfig = `name: app
images:
  - name: web
    repository: registry.example.com/app
deploy:
  host: deploy@vps
  command: /opt/bin/j-cicd-agent
  project: app-prod
`

func TestRollbackAsksTheAgentAndIsRecorded(t *testing.T) {
	st, target := setup(t, deployConfig)
	r := &recordingRunner{}
	run, err := Rollback(context.Background(), st, target, Options{Runner: r})
	if err != nil {
		t.Fatal(err)
	}
	// The handshake, then the request.
	if len(r.calls) != 2 || r.calls[0].cmd != "ssh -o BatchMode=yes -o ServerAliveInterval=15 -o ServerAliveCountMax=4 -- deploy@vps /opt/bin/j-cicd-agent 'hello' 'app-prod'" ||
		r.calls[1].cmd != "ssh -o BatchMode=yes -o ServerAliveInterval=15 -o ServerAliveCountMax=4 -- deploy@vps /opt/bin/j-cicd-agent 'request'" {
		t.Errorf("commands = %+v", r.calls)
	}
	if req, _ := r.agent.Last(); req == nil || req.Operation != protocol.OpRollback || req.Project != "app-prod" || req.RequestID != run.ID {
		t.Errorf("request = %+v (run %s)", req, run.ID)
	}
	got, _ := st.GetRun(run.ID)
	if got.Kind != store.KindRollback || got.Status != store.StatusSuccess || got.Push {
		t.Errorf("recorded run = %+v", got)
	}
}

func TestRollbackFailureIsRecorded(t *testing.T) {
	st, target := setup(t, deployConfig)
	run, err := Rollback(context.Background(), st, target, Options{Runner: &fakeRunner{failOn: "'request'"}})
	if err == nil || !strings.Contains(err.Error(), "rollback on deploy@vps failed") {
		t.Fatalf("err = %v", err)
	}
	if got, _ := st.GetRun(run.ID); got.Status != store.StatusFailed || got.Kind != store.KindRollback {
		t.Errorf("recorded run = %+v", got)
	}
}

func TestRollbackWithoutDeploySection(t *testing.T) {
	st, target := setup(t, twoSteps)
	r := &recordingRunner{}
	_, err := Rollback(context.Background(), st, target, Options{Runner: r})
	if err == nil || !strings.Contains(err.Error(), "no deploy: section") {
		t.Fatalf("err = %v", err)
	}
	if len(r.calls) != 0 {
		t.Errorf("ran commands anyway: %+v", r.calls)
	}
}

func TestRollbackWaitsForNoRun(t *testing.T) {
	// A rollback mid-build would race the build's own deploy.
	st, target := setup(t, deployConfig)
	unlock, err := st.LockProject("app")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := Rollback(context.Background(), st, target, Options{Runner: &recordingRunner{}}); !errors.Is(err, ErrBusy) {
		t.Errorf("err = %v, want ErrBusy", err)
	}
}

func TestPlanRollbackAsksTheAgentForItsStatus(t *testing.T) {
	st, target := setup(t, deployConfig)
	r := &recordingRunner{}
	plan, err := PlanRollback(context.Background(), st, target, Options{Runner: r})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 1 || r.calls[0].cmd != "ssh -o BatchMode=yes -o ServerAliveInterval=15 -o ServerAliveCountMax=4 -- deploy@vps /opt/bin/j-cicd-agent 'status' 'app-prod'" {
		t.Errorf("commands = %+v", r.calls)
	}
	if plan.Host != "deploy@vps" || len(plan.Problems) != 0 || !strings.Contains(plan.Describe(), "nothing was changed") {
		t.Errorf("plan = %+v\n%s", plan, plan.Describe())
	}
	// A plan is not a run.
	if runs, _ := st.Runs("app", 0); len(runs) != 0 {
		t.Errorf("planning recorded %d run(s)", len(runs))
	}
}

func TestPlanRollbackProblems(t *testing.T) {
	st, target := setup(t, twoSteps)
	plan, err := PlanRollback(context.Background(), st, target, Options{Runner: &recordingRunner{}})
	if err != nil || len(plan.Problems) != 1 || !strings.Contains(plan.Problems[0], "no deploy: section") {
		t.Errorf("without deploy: plan %+v, err %v", plan, err)
	}
	st, target = setup(t, deployConfig)
	plan, err = PlanRollback(context.Background(), st, target, Options{Runner: &fakeRunner{failOn: "status"}})
	if err != nil || len(plan.Problems) != 1 || !strings.Contains(plan.Describe(), "PROBLEM: asking the agent on deploy@vps") {
		t.Errorf("unreachable host: plan %+v, err %v", plan, err)
	}
}

func TestCommandRollbackRunsInTheProjectDir(t *testing.T) {
	st, target := setup(t, "name: app\nsteps: [{run: make}]\ndeploy:\n  run: make deploy\n  rollback: make rollback\n")
	r := &recordingRunner{}
	run, err := Rollback(context.Background(), st, target, Options{Runner: r})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 1 || r.calls[0].cmd != "sh -c make rollback" {
		t.Errorf("commands = %+v, want only the rollback command (no agent)", r.calls)
	}
	if got, _ := st.GetRun(run.ID); got.Kind != store.KindRollback || got.Status != store.StatusSuccess {
		t.Errorf("recorded run = %+v", got)
	}

	plan, err := PlanRollback(context.Background(), st, target, Options{Runner: r})
	if err != nil || plan.Host != "command" || plan.Command != "make rollback" || len(plan.Problems) != 0 || len(r.calls) != 1 {
		t.Errorf("plan = %+v, err %v, calls %+v", plan, err, r.calls)
	}
}

func TestCommandRollbackWithoutRollbackCommand(t *testing.T) {
	st, target := setup(t, "name: app\nsteps: [{run: make}]\ndeploy: {run: make deploy}\n")
	if _, err := Rollback(context.Background(), st, target, Options{Runner: &recordingRunner{}}); err == nil || !strings.Contains(err.Error(), "no rollback: command") {
		t.Errorf("err = %v", err)
	}
	plan, _ := PlanRollback(context.Background(), st, target, Options{Runner: &recordingRunner{}})
	if len(plan.Problems) != 1 || !strings.Contains(plan.Describe(), "PROBLEM: \"app\"'s deploy has no rollback: command") {
		t.Errorf("plan:\n%s", plan.Describe())
	}
}

// With branch:, rollback uses the config committed on the release branch
// and runs a command deploy's rollback: in a checkout of it, whatever the
// project dir holds (here: a stale config with no deploy: at all).
func TestCommandRollbackRunsInTheReleaseCheckout(t *testing.T) {
	st, target, _ := releaseRepo(t)
	gitT(t, target.Dir, "checkout", "-q", "main")
	write(t, filepath.Join(target.Dir, ".cicd.yaml"), "name: app\nbranch: main\nsteps: [{run: \"true\"}]\ndeploy:\n  run: \"true\"\n  dir: worker\n  rollback: echo reverted from $(basename $(dirname $PWD))/$(basename $PWD) for $J_CICD_PROJECT\n")
	write(t, filepath.Join(target.Dir, "worker", "keep"), "")
	gitT(t, target.Dir, "add", ".")
	gitT(t, target.Dir, "commit", "-q", "-m", "command deploy")
	gitT(t, target.Dir, "checkout", "-q", "--detach")
	write(t, filepath.Join(target.Dir, ".cicd.yaml"), "name: app\nbranch: main\nsteps: [{run: \"true\"}]\n")
	if err := os.RemoveAll(filepath.Join(target.Dir, "worker")); err != nil {
		t.Fatal(err)
	}

	plan, err := PlanRollback(context.Background(), st, target, Options{})
	if err != nil || plan.Host != "command" || !strings.HasPrefix(plan.Command, "echo reverted") || len(plan.Problems) != 0 {
		t.Fatalf("plan = %+v, err %v", plan, err)
	}
	var echo strings.Builder
	if _, err := Rollback(context.Background(), st, target, Options{Echo: &echo}); err != nil {
		t.Fatalf("%v\n%s", err, echo.String())
	}
	if !strings.Contains(echo.String(), "reverted from app/worker for app\n") {
		t.Errorf("output:\n%s", echo.String())
	}
}
