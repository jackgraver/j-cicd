package main

import (
	"errors"
	"testing"

	cli "github.com/jackgraver/j-cli"
	"j-cicd/internal/store"
)

func TestHistoryAndLogsDroppedFlags(t *testing.T) {
	for _, args := range [][]string{
		{"history", "--last"}, {"history", "--limit=5"}, {"logs", "x", "--plain"},
	} {
		if _, _, err := dispatch(t, args...); cli.ExitCode(err) != cli.ExitUsage {
			t.Errorf("%q: err = %v, want usage error", args, err)
		}
	}
}

func TestHistoryAndFindRunSkipChecks(t *testing.T) {
	st, err := openStore()
	if err != nil {
		t.Fatal(err)
	}
	start := func(kind string) store.Run {
		h, err := st.StartRun(store.Run{Project: "skipchecks", Kind: kind})
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Finish(store.StatusSuccess, ""); err != nil {
			t.Fatal(err)
		}
		return h.Run
	}
	deploy := start("")
	check := start(store.KindCheck)

	got, err := findRun(st, "skipchecks")
	if err != nil || got.ID != deploy.ID {
		t.Errorf("findRun = %v, %v; want the deploy %s", got.ID, err, deploy.ID)
	}
	if got, err := findRun(st, check.ID); err != nil || got.ID != check.ID {
		t.Errorf("a check is reachable by id: %v, %v", got.ID, err)
	}
	if errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
}
