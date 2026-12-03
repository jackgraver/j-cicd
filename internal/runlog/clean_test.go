package runlog

import "testing"

func TestCleanLine(t *testing.T) {
	for in, want := range map[string]string{
		"plain":                                "plain",
		"\x1b[1;32mok\x1b[0m done":             "ok done",
		"a 1%\rb 50%\rc 100%":                  "c 100%",
		"x\r":                                  "x",
		"bar\r\x1b[2K":                         "bar",
		"\x1b]8;;http://x\x07link\x1b]8;;\x07": "link",
	} {
		if got := CleanLine(in); got != want {
			t.Errorf("CleanLine(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestStageText(t *testing.T) {
	for _, c := range []struct{ kind, name, want string }{
		{"step", "test", "step test"}, {"artifacts", "artifacts", "artifacts"}, {"preflight", "preflight", "preflight"},
	} {
		if got := StageText(c.kind, c.name); got != c.want {
			t.Errorf("StageText(%q, %q) = %q, want %q", c.kind, c.name, got, c.want)
		}
	}
}
