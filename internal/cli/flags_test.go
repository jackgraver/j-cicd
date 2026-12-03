package cli

import (
	"flag"
	"io"
	"reflect"
	"testing"
)

type bindOpts struct {
	NoPush  bool   `flag:"no-push" help:"skip the push"`
	Verbose bool   `flag:"verbose,v" help:"say more"`
	Config  string `flag:"config" value:"path" help:"config file"`
	Method  string `flag:"method" help:"how"`
	Limit   int    `flag:"n,limit" help:"at most"`
	derived int    // untagged: not a flag
}

func TestBindFlagsParsesIntoTheStruct(t *testing.T) {
	o := bindOpts{Method: "merge", Limit: 20}
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	flags, err := BindFlags(fs, &o)
	if err != nil {
		t.Fatal(err)
	}
	if err := fs.Parse([]string{"--no-push", "-v", "--config=/c", "--limit", "5"}); err != nil {
		t.Fatal(err)
	}
	want := bindOpts{NoPush: true, Verbose: true, Config: "/c", Method: "merge", Limit: 5}
	if o != want {
		t.Errorf("parsed %+v, want %+v", o, want)
	}
	if fs.Lookup("derived") != nil {
		t.Error("an untagged field became a flag")
	}

	got := map[string]Flag{}
	for _, f := range flags {
		got[f.Names[0]] = f
	}
	for name, want := range map[string]struct{ synopsis, def string }{
		"no-push": {"--no-push", ""},
		"verbose": {"-v, --verbose", ""},
		"config":  {"--config path", ""},
		"method":  {"--method string", `"merge"`},
		"n":       {"-n, --limit int", "20"},
	} {
		if f := got[name]; f.Synopsis() != want.synopsis || f.Default != want.def {
			t.Errorf("%s: synopsis %q default %q, want %q %q", name, f.Synopsis(), f.Default, want.synopsis, want.def)
		}
	}
	if len(flags) != 5 {
		t.Errorf("got %d flags, want 5", len(flags))
	}
}

func TestBindFlagsRejects(t *testing.T) {
	cases := map[string]any{
		"not a pointer": bindOpts{},
		"not a struct":  new(int),
		"unsupported": &struct {
			D float64 `flag:"d"`
		}{},
		"slice": &struct {
			S []string `flag:"s"`
		}{},
		"unexported": &struct {
			x bool `flag:"x"`
		}{},
		"empty name": &struct {
			X bool `flag:"x,"`
		}{},
		"dashed name": &struct {
			X bool `flag:"-x"`
		}{},
		"bool with value": &struct {
			X bool `flag:"x" value:"v"`
		}{},
		"same name twice": &struct {
			A bool `flag:"a"`
			B bool `flag:"a"`
		}{},
	}
	for name, opts := range cases {
		fs := flag.NewFlagSet("x", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		if _, err := BindFlags(fs, opts); err == nil {
			t.Errorf("%s: BindFlags(%s) succeeded", name, reflect.TypeOf(opts))
		}
	}
}
