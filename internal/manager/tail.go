package manager

import (
	"bytes"
	"sync"

	"j-cicd/internal/runlog"
)

// tailWriter keeps the last few lines written to it, so a failed run can
// show the end of the failing command's output without the rest.
type tailWriter struct {
	mu    sync.Mutex
	max   int
	lines []string
	part  []byte // an unfinished last line
	// kept is set by keep: the tail is final, and ignores writes and
	// resets.
	kept bool
}

func newTail(maxLines int) *tailWriter { return &tailWriter{max: maxLines} }

func (t *tailWriter) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.kept {
		return len(p), nil
	}
	t.write(p)
	return len(p), nil
}

func (t *tailWriter) write(p []byte) {
	data := append(t.part, p...)
	for {
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			break
		}
		t.lines = append(t.lines, runlog.CleanLine(string(data[:i])))
		data = data[i+1:]
	}
	t.part = append([]byte(nil), data...)
	if extra := len(t.lines) - t.max; extra > 0 {
		t.lines = append([]string(nil), t.lines[extra:]...)
	}
}

// Lines returns the retained lines, including an unfinished last one.
func (t *tailWriter) Lines() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := append([]string(nil), t.lines...)
	if len(t.part) > 0 {
		out = append(out, runlog.CleanLine(string(t.part)))
		if len(out) > t.max {
			out = out[len(out)-t.max:]
		}
	}
	return out
}

// reset forgets everything written so far, unless the tail is kept.
func (t *tailWriter) reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.kept {
		t.lines, t.part = nil, nil
	}
}

// keep makes p (the failing stage's output) the tail for good: later
// writes and resets are ignored.
func (t *tailWriter) keep(p []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.lines, t.part = nil, nil
	t.write(p)
	t.kept = true
}
