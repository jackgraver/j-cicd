package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"j-cicd/internal/config"
)

func demoCfg(t *testing.T) *config.Config {
	return loaded(t, &config.Config{
		Name: "demo",
		Steps: []config.Step{
			{Name: "build", Run: "make build"},
			{Name: "test", Run: "make test"},
		},
		Images: []config.Image{{Repository: "example.com/demo"}},
	})
}

func TestStagesRecordedOnSuccess(t *testing.T) {
	p := testPipeline("/proj", &fakeRunner{}, true)
	res, err := p.Run(context.Background(), demoCfg(t))
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	var got []string
	for _, s := range res.Stages {
		if s.Status != StageOK || s.ExitCode != -1 || s.TimedOut {
			t.Errorf("stage %s = %+v, want ok with no exit code", s.Name, s)
		}
		got = append(got, s.Kind+":"+s.Name)
	}
	assertCalls(t, got, []string{"docker-check:docker-check", "step:build", "step:test", "build:example.com/demo", "push:example.com/demo"})
}

func TestStageErrorCarriesExitCodeAndStage(t *testing.T) {
	exit3 := exec.Command("sh", "-c", "exit 3").Run()
	runner := &fakeRunner{failOn: "make test", err: exit3}
	p := testPipeline("/proj", runner, true)

	res, err := p.Run(context.Background(), demoCfg(t))
	var se *StageError
	if !errors.As(err, &se) {
		t.Fatalf("error %v is not a StageError", err)
	}
	if se.Kind != KindStep || se.Stage != "test" || se.ExitCode != 3 || se.TimedOut {
		t.Errorf("StageError = %+v, want step/test exit 3", se)
	}
	// The message is what runs have always said.
	if want := `step "test" failed: exit status 3`; err.Error() != want {
		t.Errorf("error = %q, want %q", err, want)
	}
	if !errors.Is(err, exit3) {
		t.Error("the underlying error should still be reachable with errors.Is")
	}

	stages := res.Stages
	last := stages[len(stages)-1]
	if last.Name != "test" || last.Status != StageFailed || last.ExitCode != 3 {
		t.Errorf("last stage = %+v, want test failed with exit 3", last)
	}
	if stages[len(stages)-2].Status != StageOK {
		t.Errorf("the stage before the failure = %+v, want ok", stages[len(stages)-2])
	}
}

func TestStageErrorMarksTimeout(t *testing.T) {
	cfg := loaded(t, &config.Config{
		Name:  "demo",
		Steps: []config.Step{{Name: "hang", Run: "sleep forever", Timeout: &config.Duration{Duration: 10 * time.Millisecond}}},
	})
	p := testPipeline("/proj", &fakeRunner{block: true}, true)

	res, err := p.Run(context.Background(), cfg)
	var se *StageError
	if !errors.As(err, &se) || !se.TimedOut || se.ExitCode != -1 {
		t.Fatalf("error = %#v, want a timed-out StageError with no exit code", err)
	}
	if s := res.Stages[0]; !s.TimedOut || s.Status != StageFailed {
		t.Errorf("stage = %+v, want failed and timed out", s)
	}
}

func TestBuildFailureIsAttributedToTheImage(t *testing.T) {
	runner := &fakeRunner{failOn: "docker build"}
	_, err := testPipeline("/proj", runner, true).Run(context.Background(), demoCfg(t))
	var se *StageError
	if !errors.As(err, &se) || se.Kind != KindBuild || se.Stage != "example.com/demo" {
		t.Fatalf("error = %#v, want a build failure of image example.com/demo", err)
	}
}

// A verify failure belongs to the check that failed, named by its URL, and
// each stage announces itself through the tracker's OnBegin (even ones with no progress
// line), so a log marker exists for every stage a failure can name.
func TestVerifyFailureNamesTheCheckAndStagesAnnounceThemselves(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"commit":"stalestalest"}`)
	}))
	defer srv.Close()

	var announced []string
	p := verifyPipeline(&fakeRunner{})
	p.opts.Stages.OnBegin = func(kind, name string, _ bool) { announced = append(announced, kind+":"+name) }
	res, err := p.Run(context.Background(), verifyConfig(t, srv.URL, "20ms"))

	var se *StageError
	if !errors.As(err, &se) || se.Kind != KindVerify || se.Stage != srv.URL {
		t.Fatalf("error = %#v, want a verify failure of %s", err, srv.URL)
	}
	if len(announced) == 0 || announced[len(announced)-1] != "verify:"+srv.URL {
		t.Errorf("announced stages = %v, want the last to be verify:%s", announced, srv.URL)
	}
	var got []string
	for _, s := range res.Stages {
		got = append(got, s.Kind+":"+s.Name)
	}
	if strings.Join(got, " ") != strings.Join(announced, " ") {
		t.Errorf("stages %v != announced %v", got, announced)
	}
}

// The verify attempts are lines no command printed; Detail is how a caller
// gets them (the failure tail), so a verify failure isn't left with none.
func TestVerifyAttemptsGoToDetail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"commit":"stalestalest"}`)
	}))
	defer srv.Close()

	var detail strings.Builder
	p := verifyPipeline(&fakeRunner{})
	p.opts.Detail = &detail
	if _, err := p.Run(context.Background(), verifyConfig(t, srv.URL, "60ms")); err == nil {
		t.Fatal("Run succeeded against a site serving another release")
	}
	for _, want := range []string{"[verify] GET " + srv.URL, "[verify] attempt 1:", "stalestalest", "still not serving this release"} {
		if !strings.Contains(detail.String(), want) {
			t.Errorf("detail lacks %q:\n%s", want, detail.String())
		}
	}
	if regexp.MustCompile(`\d{4}/\d{2}/\d{2}`).MatchString(detail.String()) {
		t.Errorf("detail lines carry the log's timestamp:\n%s", detail.String())
	}
}

// Concurrent stages end on their own: Begin closes only the sequential
// stage before it, never one that runs alongside others.
func TestTrackerConcurrentStages(t *testing.T) {
	var tr StageTracker
	type ended struct {
		name, out string
		failed    bool
	}
	var begun []string
	var ends []ended
	tr.OnBegin = func(kind, name string, concurrent bool) {
		begun = append(begun, fmt.Sprintf("%s:%s:%v", kind, name, concurrent))
	}
	tr.OnEnd = func(kind, name string, out []byte, err error) {
		ends = append(ends, ended{name, string(out), err != nil})
	}

	tr.Begin(KindDocker, KindDocker)
	tr.End(nil)
	a := tr.Start(KindStep, "a")
	b := tr.Start(KindStep, "b")
	fmt.Fprintln(a, "from a")
	fmt.Fprintln(b, "from b")
	if tr.Current() != KindDocker {
		t.Errorf("Current = %q, want the last sequential stage", tr.Current())
	}
	exit3 := exec.Command("sh", "-c", "exit 3").Run()
	b.End(stageErr(KindStep, "b", exit3, "step b failed"))
	b.End(nil) // only the first End counts
	a.End(nil)

	// A sequential stage that begins later leaves the concurrent ones alone.
	tr.Begin(KindBuild, "img")
	tr.End(nil)

	if want := "docker-check:docker-check:false step:a:true step:b:true build:img:false"; strings.Join(begun, " ") != want {
		t.Errorf("OnBegin calls = %v, want %s", begun, want)
	}
	if len(ends) != 2 || ends[0] != (ended{"b", "from b\n", true}) || ends[1] != (ended{"a", "from a\n", false}) {
		t.Errorf("OnEnd calls = %+v, want b (failed, its own output) then a", ends)
	}
	var got []string
	for _, s := range tr.Stages() {
		got = append(got, fmt.Sprintf("%s:%s:%d", s.Name, s.Status, s.ExitCode))
	}
	if want := "docker-check:ok:-1 a:ok:-1 b:failed:3 img:ok:-1"; strings.Join(got, " ") != want {
		t.Errorf("stages = %v, want %s (in start order)", got, want)
	}
}

// Start, End and Stages are safe to use from many goroutines (run with
// -race), and the hooks are never called concurrently.
func TestTrackerIsSafeForConcurrentUse(t *testing.T) {
	var tr StageTracker
	inHook := 0
	check := func() {
		inHook++
		if inHook != 1 {
			t.Error("hooks called concurrently")
		}
		_ = tr.Stages()
		inHook--
	}
	tr.OnBegin = func(string, string, bool) { check() }
	tr.OnEnd = func(string, string, []byte, error) { check() }
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := tr.Start(KindStep, fmt.Sprint(i))
			fmt.Fprintln(s, "line")
			s.End(nil)
		}()
	}
	wg.Wait()
	if n := len(tr.Stages()); n != 20 {
		t.Errorf("%d stages, want 20", n)
	}
}

// Stages returns a copy, so a caller can't see (or race with) later changes.
func TestTrackerStagesIsACopy(t *testing.T) {
	var tr StageTracker
	tr.Begin(KindStep, "a")
	got := tr.Stages()
	tr.End(nil)
	if got[0].Status != StageRunning {
		t.Errorf("copy changed to %q", got[0].Status)
	}
}
