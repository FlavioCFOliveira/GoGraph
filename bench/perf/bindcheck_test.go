package perf

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
)

// nopTask does nothing and counts one.
type nopTask struct{}

func (nopTask) Setup(context.Context, *RunContext) error { return nil }
func (nopTask) Do(context.Context, *RunContext, Worker) (Result, error) {
	return Result{Count: 1}, nil
}
func (nopTask) Teardown(context.Context, *RunContext, Result) error { return nil }

// bindCheckRegistry registers Solo (Serial) and Pick(kind), whose Check
// accepts kind "a" or "b" only.
func bindCheckRegistry(t *testing.T) *Registry {
	t.Helper()
	r := NewRegistry()
	newNop := func(Params) (Task, error) { return nopTask{}, nil }
	if err := errors.Join(
		r.Register(&TaskType{Name: "Solo", Unit: "op", Serial: true, New: newNop}),
		r.Register(&TaskType{Name: "Pick", Unit: "op", New: newNop,
			Params: []ParamSpec{{Name: "kind", Kind: KindString, Default: "a"}},
			Check: func(p Params) error {
				k, err := p.Str("kind")
				if err != nil {
					return err
				}
				if k != "a" && k != "b" {
					return fmt.Errorf("kind %q is not a or b", k)
				}
				return nil
			}}),
	); err != nil {
		t.Fatal(err)
	}
	return r
}

func bindText(r *Registry, text string) error {
	s, err := script.Parse("t.bench", strings.NewReader(text))
	if err != nil {
		return err
	}
	_, err = Bind(s, r)
	return err
}

// TestBindSerial: a Serial task binds outside concurrency and fails Bind
// anywhere beneath a parallel block or in a background item, naming the task
// and the block.
func TestBindSerial(t *testing.T) {
	t.Parallel()
	r := bindCheckRegistry(t)
	for _, ok := range []string{"Solo\n", "{ \"S\" Solo } : 3\n", "{ { Solo } : * } : 1\n"} {
		if err := bindText(r, "---\n"+ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for body, block := range map[string]string{
		"[ Solo ] : 1\n":                       "Par_1",
		"{ \"Outer\" [ { Solo } : 2 ] : 4 }\n": "Outer/Par_4",
		"[ { \"In\" { Solo } : * } ] : 2\n":    "Par_2",
		"{ \"Bg\" Solo } &\n":                  "Bg",
		"Solo &\n":                             "Solo",
	} {
		err := bindText(r, "---\n"+body)
		if !errors.Is(err, ErrInvalidValue) || !strings.Contains(err.Error(), "task Solo is serial") || !strings.Contains(err.Error(), `"`+block+`"`) {
			t.Errorf("%q: %v; want a serial refusal naming block %q", body, err, block)
		}
	}
}

// TestBindCheck: TaskType.Check rejects invalid parameter values at bind
// time, defaults included, and accepts valid ones.
func TestBindCheck(t *testing.T) {
	t.Parallel()
	r := bindCheckRegistry(t)
	for _, ok := range []string{"Pick\n", "Pick(kind: \"b\")\n", "[ Pick(kind: \"a\") ] : 2\n"} {
		if err := bindText(r, "---\n"+ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	err := bindText(r, "---\n{ Pick(kind: \"z\") } : 2\n")
	if !errors.Is(err, ErrInvalidValue) || !strings.Contains(err.Error(), `kind "z" is not a or b`) {
		t.Fatalf("got %v; want the Check error", err)
	}
}

// TestScaleProperty: scale is an engine property, default small, limited to
// tiny, small and large.
func TestScaleProperty(t *testing.T) {
	t.Parallel()
	r := bindCheckRegistry(t)
	if err := r.RegisterProperty(ParamSpec{Name: PropScale, Kind: KindString}); err == nil {
		t.Fatal("a family re-registered the engine property scale")
	}
	for _, v := range []string{ScaleTiny, ScaleSmall, ScaleLarge} {
		if err := bindText(r, "scale = "+v+"\n---\nSolo\n"); err != nil {
			t.Errorf("scale %s: %v", v, err)
		}
	}
	if err := bindText(r, "scale = huge\n---\nSolo\n"); !errors.Is(err, ErrInvalidValue) {
		t.Fatalf("scale = huge: %v", err)
	}
	s, err := script.Parse("t.bench", strings.NewReader("---\nSolo\n"))
	if err != nil {
		t.Fatal(err)
	}
	p, err := Bind(s, r)
	if err != nil {
		t.Fatal(err)
	}
	for _, prop := range p.Properties() {
		if prop.Name == PropScale && (len(prop.Values) != 1 || prop.Values[0] != ScaleSmall) {
			t.Fatalf("scale default %v, want small", prop.Values)
		}
	}
}

// TestPropertyOptions: a property's Check, NoSweep and RequiresTask fail
// Bind; Register rejects them on a task parameter and an invalid default.
func TestPropertyOptions(t *testing.T) {
	t.Parallel()
	r := bindCheckRegistry(t)
	check := func(s string) error {
		if s != "x" && s != "y" {
			return fmt.Errorf("%q is not x or y", s)
		}
		return nil
	}
	if err := r.RegisterProperty(ParamSpec{Name: "be", Kind: KindString, Default: "x", Check: check, NoSweep: true, RequiresTask: "Solo"}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, text, want string
	}{
		{"valid", "be = y\n---\nSolo\n", ""},
		{"default unset", "---\nPick\n", ""},
		{"check", "be = z\n---\nSolo\n", `"z" is not x or y`},
		{"sweep", "be = sweep(b: x, y)\n---\nSolo\n", "cannot be swept"},
		{"requires task", "be = x\n---\nPick\n", "runs no Solo task"},
		{"disabled task counts", "be = x\n---\n-Solo\n", ""},
	}
	for _, c := range cases {
		err := bindText(r, c.text)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: Bind = %v, want nil", c.name, err)
		case c.want != "" && (!errors.Is(err, ErrInvalidValue) || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: Bind = %v, want ErrInvalidValue with %q", c.name, err, c.want)
		}
	}
	if err := r.RegisterProperty(ParamSpec{Name: "bad", Kind: KindString, Default: "z", Check: check}); err == nil {
		t.Error("RegisterProperty accepted a default its Check rejects")
	}
	for _, p := range []ParamSpec{
		{Name: "p", Kind: KindString, Check: check},
		{Name: "p", Kind: KindString, NoSweep: true},
		{Name: "p", Kind: KindString, RequiresTask: "Solo"},
	} {
		if err := r.Register(&TaskType{Name: "T", Unit: "op", Params: []ParamSpec{p}, New: func(Params) (Task, error) { return nopTask{}, nil }}); err == nil {
			t.Errorf("Register accepted a task parameter with a property-only option: %+v", p)
		}
	}
}
