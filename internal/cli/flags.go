package cli

import (
	"flag"
	"fmt"
	"reflect"
	"strconv"
	"strings"
)

// Flag describes one flag BindFlags registered, for help and for telling
// which flags an invocation set.
type Flag struct {
	// Names is the flag's name followed by its aliases ("verbose", "v").
	Names []string
	// Value names the flag's argument in help ("path"); "" for a bool.
	Value string
	Help  string
	// Default is the preset value as help shows it; "" when it's the
	// zero value, which help doesn't mention.
	Default string
}

// Synopsis is how help spells the flag: "-v, --verbose" or "--tail N".
// One-letter names take one dash and longer ones two, though the flag
// package accepts either.
func (f Flag) Synopsis() string {
	names := make([]string, len(f.Names))
	for i, n := range f.Names {
		names[i] = dashed(n)
	}
	// Short spellings first, the way most tools list them.
	if len(f.Names) > 1 && len(f.Names[0]) > 1 && len(f.Names[len(f.Names)-1]) == 1 {
		names = append(names[len(names)-1:], names[:len(names)-1]...)
	}
	s := strings.Join(names, ", ")
	if f.Value != "" {
		s += " " + f.Value
	}
	return s
}

func dashed(name string) string {
	if len(name) == 1 {
		return "-" + name
	}
	return "--" + name
}

// BindFlags registers a flag on fs for every tagged field of the struct
// opts points to, so a command declares its flags as data:
//
//	type runOpts struct {
//		NoPush bool   `flag:"no-push" help:"build but don't push"`
//		Commit string `flag:"commit" value:"rev" help:"build this commit"`
//		Limit  int    `flag:"n,limit" help:"at most this many"`
//	}
//
// The tag's first name is the flag, any others are aliases for it; value
// names the argument in help (default: the field's type). The field's
// value when BindFlags runs is the flag's default, and parsing writes
// straight into the field. Untagged fields are left alone, so options can
// carry what validation works out. Only bool, string and int fields are
// supported; anything else, an unexported tagged field or a name fs
// already has is an error rather than a flag that silently isn't there.
func BindFlags(fs *flag.FlagSet, opts any) ([]Flag, error) {
	v := reflect.ValueOf(opts)
	if v.Kind() != reflect.Pointer || v.Elem().Kind() != reflect.Struct {
		return nil, fmt.Errorf("bind flags: want a pointer to a struct, got %T", opts)
	}
	v = v.Elem()
	var flags []Flag
	for i := 0; i < v.NumField(); i++ {
		field := v.Type().Field(i)
		tag, ok := field.Tag.Lookup("flag")
		if !ok {
			continue
		}
		where := v.Type().Name() + "." + field.Name
		if !field.IsExported() {
			return nil, fmt.Errorf("bind flags: %s is tagged but unexported, so the flag package can't set it", where)
		}
		names := strings.Split(tag, ",")
		for _, n := range names {
			if n == "" || strings.HasPrefix(n, "-") || strings.ContainsAny(n, " =") {
				return nil, fmt.Errorf("bind flags: %s: bad flag name %q", where, n)
			}
			if fs.Lookup(n) != nil {
				return nil, fmt.Errorf("bind flags: %s: flag -%s is already defined", where, n)
			}
		}
		f := Flag{Names: names, Help: field.Tag.Get("help"), Value: field.Tag.Get("value")}
		ptr := v.Field(i).Addr().Interface()
		switch p := ptr.(type) {
		case *bool:
			if f.Value != "" {
				return nil, fmt.Errorf("bind flags: %s: a bool flag takes no value", where)
			}
			if *p {
				f.Default = "true"
			}
			for _, n := range names {
				fs.BoolVar(p, n, *p, f.Help)
			}
		case *string:
			if f.Value == "" {
				f.Value = "string"
			}
			if *p != "" {
				f.Default = strconv.Quote(*p)
			}
			for _, n := range names {
				fs.StringVar(p, n, *p, f.Help)
			}
		case *int:
			if f.Value == "" {
				f.Value = "int"
			}
			if *p != 0 {
				f.Default = strconv.Itoa(*p)
			}
			for _, n := range names {
				fs.IntVar(p, n, *p, f.Help)
			}
		default:
			return nil, fmt.Errorf("bind flags: %s: unsupported type %s (use bool, string or int)", where, field.Type)
		}
		flags = append(flags, f)
	}
	return flags, nil
}
