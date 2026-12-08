package report

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"j-cicd/internal/manager"
	"j-cicd/internal/store"
)

func TestNextStepsAfterVerifyFailureOffersRollback(t *testing.T) {
	r := store.Run{ID: "r1", Project: "app", Status: store.StatusFailed, Deployed: true,
		Failure: &store.RunFailure{Kind: "verify", Stage: "deploy@vps"}}
	if got := NextSteps(r); !slices.Contains(got, "j-cicd rollback app") {
		t.Errorf("next = %v, want a rollback hint for a deployed run", got)
	}
	if got := NextSteps(store.Run{ID: "r2", Status: store.StatusSuccess}); got != nil {
		t.Errorf("next for success = %v", got)
	}
}

func TestNextStepUsesTheUnambiguousStageForm(t *testing.T) {
	// A cancelled run's failure has no stage kind; the stage record has it.
	r := store.Run{ID: "r", Project: "app", Status: store.StatusCancelled,
		Failure: &store.RunFailure{Kind: store.FailureCancelled, Stage: "test"},
		Stages:  []store.RunStage{{Name: "setup", Kind: "step", Status: "ok"}, {Name: "test", Kind: "step", Status: "failed"}}}
	if got := NextSteps(r); len(got) == 0 || got[0] != "j-cicd logs r --stage 'step test'" {
		t.Errorf("next = %v", got)
	}
	// A stage named for its kind is just the kind.
	r.Failure.Stage, r.Stages = "artifacts", []store.RunStage{{Name: "artifacts", Kind: "artifacts", Status: "failed"}}
	if got := NextSteps(r); got[0] != "j-cicd logs r --stage artifacts" {
		t.Errorf("next = %v", got)
	}
}

func TestShellQuote(t *testing.T) {
	for in, want := range map[string]string{"test": "test", "step test": "'step test'", "it's": `'it'\''s'`} {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestBriefLine(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r := store.Run{Project: "app", Revision: "abc123", Status: store.StatusSuccess, StartedAt: start, FinishedAt: start.Add(43 * time.Second),
		Deployed: true, Verified: []store.RunVerify{{URL: "u"}}}
	if got, want := BriefLine(r), "ok app abc123 deployed verified 43s"; got != want {
		t.Errorf("BriefLine = %q, want %q", got, want)
	}
	r = store.Run{Project: "app", Kind: store.KindCheck, StartedAt: start, FinishedAt: start.Add(2 * time.Second)}
	if got, want := BriefLine(r), "ok app - checked 2s"; got != want {
		t.Errorf("BriefLine = %q, want %q", got, want)
	}
	r = store.Run{Project: "app", Kind: store.KindMerge, Revision: "abc123", StartedAt: start, FinishedAt: start.Add(40 * time.Second),
		PR: &store.RunPR{Number: 12, Merged: true, MergeCommit: "1234567890abcdef1234"}}
	if got, want := BriefLine(r), "ok app abc123 merged #12 1234567890ab 40s"; got != want {
		t.Errorf("BriefLine = %q, want %q", got, want)
	}
}

func TestBriefFailureOmitsStages(t *testing.T) {
	code := 1
	r := store.Run{ID: "r1", Project: "app", Status: store.StatusFailed,
		Stages:  []store.RunStage{{Name: "build", Kind: "step", Status: "ok"}, {Name: "test", Kind: "step", Status: "failed"}},
		Failure: &store.RunFailure{Kind: "step", Stage: "test", ExitCode: &code, Message: "boom"}}
	b, err := json.Marshal(BriefFailureOf(r, 1))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), `"stages"`) || !strings.Contains(string(b), `"failure"`) || !strings.Contains(string(b), "logs r1 --stage 'step test'") {
		t.Errorf("brief failure = %s", b)
	}
}

func TestRefusedDeployIsNotInternal(t *testing.T) {
	e := ErrorOf(fmt.Errorf("%w: this deploy would fail: dirty", manager.ErrRefused), 1, "app")
	if e.ErrorKind != errKindRefused || len(e.Next) == 0 {
		t.Errorf("error = %+v", e)
	}
}

func TestBriefLineCountsReusedSteps(t *testing.T) {
	r := store.Run{Project: "app", Revision: "abc123", Status: store.StatusSuccess, Kind: store.KindCheck,
		Stages: []store.RunStage{{Name: "e2e", Kind: "step", Status: "ok", ReusedFrom: "r1"}, {Name: "lint", Kind: "step", Status: "ok"}}}
	if got := BriefLine(r); !strings.HasPrefix(got, "ok app abc123 checked ") || !strings.HasSuffix(got, " (1 reused)") {
		t.Errorf("BriefLine = %q", got)
	}
}
