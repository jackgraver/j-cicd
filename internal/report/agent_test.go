package report

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"j-cicd/internal/store"
)

func TestNextStepsForAgentOutcomes(t *testing.T) {
	agent := &store.RunAgent{Host: "deploy@vps", Project: "st", Outcome: "rollback_failed"}
	status := "ssh deploy@vps j-cicd-agent status st"

	failed := store.Run{ID: "r1", Project: "app", Status: store.StatusFailed, Agent: agent,
		Failure: &store.RunFailure{Kind: store.FailureRollbackFailed, Stage: "deploy@vps"}}
	if got := NextSteps(failed); !slices.Contains(got, status) || !slices.Contains(got, "j-cicd rollback app") {
		t.Errorf("rollback-failed next = %v", got)
	}

	unknown := store.Run{ID: "r2", Project: "app", Status: store.StatusFailed,
		Agent:   &store.RunAgent{Host: "local", Project: "tool", Outcome: "unknown"},
		Failure: &store.RunFailure{Kind: store.FailureDeployOutcomeUnknown, Stage: "local"}}
	if got := NextSteps(unknown); !slices.Contains(got, "j-cicd-agent status tool") || slices.Contains(got, "j-cicd rollback app") {
		t.Errorf("outcome-unknown next = %v", got)
	}

	rolledBack := store.Run{ID: "r3", Project: "app", Status: store.StatusFailed, Agent: agent,
		Failure: &store.RunFailure{Kind: store.FailureDeployRolledBack, Stage: "deploy@vps"}}
	if got := NextSteps(rolledBack); slices.Contains(got, status) || slices.Contains(got, "j-cicd rollback app") {
		t.Errorf("a clean rollback needs no attention: next = %v", got)
	}

	// --brief carries the kind, and --json the agent's answer.
	brief, _ := json.Marshal(BriefFailureOf(failed, 1))
	if !strings.Contains(string(brief), `"kind":"rollback-failed"`) {
		t.Errorf("brief = %s", brief)
	}
	full, _ := json.Marshal(ResultOf(failed, 1))
	if !strings.Contains(string(full), `"agent":{"host":"deploy@vps","project":"st","outcome":"rollback_failed"`) {
		t.Errorf("json = %s", full)
	}
}
