package runlog

import (
	"regexp"
	"strings"
	"testing"
)

const sampleLog = `2026/01/01 00:00:00 run x of "app"
== stage step build ==
[build] make build
compiling
== stage step test ==
[test] make test
ok pkg/a
FAIL pkg/b
exit status 1
== stage build app ==
`

func TestStageFilter(t *testing.T) {
	for _, stage := range []string{"test", "step test", "STEP TEST"} {
		out, err := Filter{Stage: stage}.Apply([]byte(sampleLog))
		if err != nil {
			t.Fatalf("%q: %v", stage, err)
		}
		want := "== stage step test ==\n[test] make test\nok pkg/a\nFAIL pkg/b\nexit status 1\n"
		if string(out) != want {
			t.Errorf("--stage %q =\n%s\nwant\n%s", stage, out, want)
		}
	}
}

func TestStageNameMatchesExactlyNotBySuffix(t *testing.T) {
	log := "== stage step integration test ==\nslow\n== stage step test ==\nfast\n"
	out, err := Filter{Stage: "test"}.Apply([]byte(log))
	if err != nil || string(out) != "== stage step test ==\nfast\n" {
		t.Errorf("--stage test = %q, %v; must not include \"integration test\"", out, err)
	}
}

func TestStageFilterUnknownListsStages(t *testing.T) {
	_, err := Filter{Stage: "lint"}.Apply([]byte(sampleLog))
	if err == nil || !strings.Contains(err.Error(), "step build, step test, build app") {
		t.Errorf("err = %v, want it to list the stages the run had", err)
	}
	_, err = Filter{Stage: "x"}.Apply([]byte("no markers here\n"))
	if err == nil || !strings.Contains(err.Error(), "no stage markers") {
		t.Errorf("err = %v, want a note that the log has no markers", err)
	}
}

func TestGrepWithContext(t *testing.T) {
	out, _ := Filter{Grep: regexp.MustCompile("FAIL|compiling"), Context: 1}.Apply([]byte(sampleLog))
	want := "[build] make build\ncompiling\n== stage step test ==\n--\nok pkg/a\nFAIL pkg/b\nexit status 1\n"
	if string(out) != want {
		t.Errorf("got\n%s\nwant\n%s", out, want)
	}
	out, _ = Filter{Grep: regexp.MustCompile("FAIL")}.Apply([]byte(sampleLog))
	if string(out) != "FAIL pkg/b\n" {
		t.Errorf("no Context: %q", out)
	}
}

func TestStageThenTailThenPlain(t *testing.T) {
	log := "== stage step t ==\n\x1b[31mred\x1b[0m\nbar 1%\rbar 100%\nlast\n"
	out, _ := Filter{Plain: true, Stage: "t", Tail: 2}.Apply([]byte(log))
	if string(out) != "bar 100%\nlast\n" {
		t.Errorf("got %q", out)
	}
}

func TestZeroFilterKeepsLogAndEmptyIsEmpty(t *testing.T) {
	if out, _ := (Filter{}).Apply([]byte(sampleLog)); string(out) != sampleLog {
		t.Errorf("zero filter changed the log:\n%s", out)
	}
	if out, err := (Filter{Plain: true}).Apply(nil); err != nil || len(out) != 0 {
		t.Errorf("empty log: %q, %v", out, err)
	}
}
