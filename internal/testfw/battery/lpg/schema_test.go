package lpg_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/schema"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
)

// TestSchemaValidate: over random schemas — declared property kinds, label
// requirements naming declared and undeclared properties — Validate and
// ValidateNode equal a brute-force evaluation of their documented rules on
// random values and nodes: Validate refuses an undeclared key with
// ErrUnknownProperty and a kind other than the declared one with
// ErrTypeMismatch; ValidateNode refuses a node missing a property one of its
// labels requires with ErrMissingRequired (checked first) and otherwise a
// declared property of another kind with ErrTypeMismatch, and ignores
// undeclared properties. Redeclaring a key with another kind fails and with the
// same kind returns the same id; a token over MaxTokenLen bytes is refused.
func TestSchemaValidate(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	kinds := randgen.Kinds()
	labels := []string{"L0", "L1", "L2", "L3"}
	propNames := []string{"p0", "p1", "p2", "p3", "p4", "p5", "u0", "u1"} // u* never declared
	for round := range testfw.AtLeast(r, 30) {
		s := schema.New(lpg.NewLabelRegistry(), lpg.NewPropertyKeyRegistry())
		declared := map[string]lpg.PropertyKind{}
		for _, p := range propNames[:6] {
			if r.IntN(4) == 0 {
				continue
			}
			k := testfw.Pick(r, kinds)
			id, err := s.RegisterProperty(p, k)
			if err != nil {
				t.Fatalf("round %d: RegisterProperty(%s, %d): %v", round, p, k, err)
			}
			if id2, err := s.RegisterProperty(p, k); err != nil || id2 != id {
				t.Fatalf("round %d: re-registering %s with the same kind = %d, %v; want %d, nil", round, p, id2, err, id)
			}
			other := testfw.Pick(r, kinds)
			if other != k {
				if _, err := s.RegisterProperty(p, other); err == nil {
					t.Fatalf("round %d: re-registering %s as kind %d over %d succeeded", round, p, other, k)
				}
			}
			declared[p] = k
		}
		required := map[string][]string{}
		for range r.IntN(6) {
			l, p := testfw.Pick(r, labels), testfw.Pick(r, propNames)
			s.RequireProperty(l, p)
			required[l] = append(required[l], p)
		}
		for range 50 {
			p := testfw.Pick(r, propNames)
			v := randgen.PropertyValue(r, nil, 32)
			err := s.Validate(p, v)
			k, ok := declared[p]
			switch {
			case !ok && !errors.Is(err, schema.ErrUnknownProperty):
				t.Fatalf("round %d: Validate(%s undeclared, %s): %v, want ErrUnknownProperty", round, p, render(v), err)
			case ok && k != v.Kind() && !errors.Is(err, schema.ErrTypeMismatch):
				t.Fatalf("round %d: Validate(%s kind %d, kind %d): %v, want ErrTypeMismatch", round, p, k, v.Kind(), err)
			case ok && k == v.Kind() && err != nil:
				t.Fatalf("round %d: Validate(%s kind %d, matching value): %v", round, p, k, err)
			}
		}
		for range 50 {
			var nodeLabels []string
			for _, l := range labels {
				if r.IntN(2) == 0 {
					nodeLabels = append(nodeLabels, l)
				}
			}
			props := map[string]lpg.PropertyValue{}
			for _, p := range propNames {
				if r.IntN(2) == 0 {
					continue
				}
				if k, ok := declared[p]; ok && r.IntN(3) > 0 {
					props[p] = randgen.PropertyValue(r, []lpg.PropertyKind{k}, 32)
				} else {
					props[p] = randgen.PropertyValue(r, nil, 32)
				}
			}
			var want error
			for _, l := range nodeLabels {
				for _, p := range required[l] {
					if _, ok := props[p]; !ok {
						want = schema.ErrMissingRequired
					}
				}
			}
			if want == nil {
				for p, v := range props {
					if k, ok := declared[p]; ok && k != v.Kind() {
						want = schema.ErrTypeMismatch
					}
				}
			}
			err := s.ValidateNode(nodeLabels, props)
			if (want == nil) != (err == nil) || want != nil && !errors.Is(err, want) {
				t.Fatalf("round %d: ValidateNode(%v, {%s}) with requirements %v and declarations %v: %v, want %v", round, nodeLabels, renderProps(props), required, declared, err, want)
			}
		}
	}
	s := schema.New(lpg.NewLabelRegistry(), lpg.NewPropertyKeyRegistry())
	long := strings.Repeat("x", lpg.MaxTokenLen+1)
	if _, err := s.RegisterLabel(long); !errors.Is(err, lpg.ErrTokenTooLong) {
		t.Fatalf("RegisterLabel of %d bytes: %v, want ErrTokenTooLong", len(long), err)
	}
	if _, err := s.RegisterProperty(long, lpg.PropInt64); !errors.Is(err, lpg.ErrTokenTooLong) {
		t.Fatalf("RegisterProperty of %d bytes: %v, want ErrTokenTooLong", len(long), err)
	}
}

// TestSchemaInstalled: a schema installed with SetValidator refuses a mistyped
// SetNodeProperty with ErrTypeMismatch and writes nothing, admits a matching
// one, and Graph.ValidateNode refuses a node missing a required property with
// ErrMissingRequired until the property is set.
func TestSchemaInstalled(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	g := newMemGraph(t)
	s := schema.New(lpg.NewLabelRegistry(), lpg.NewPropertyKeyRegistry())
	kinds := randgen.Kinds()
	k := testfw.Pick(r, kinds)
	if _, err := s.RegisterProperty("p", k); err != nil {
		t.Fatalf("RegisterProperty: %v", err)
	}
	s.RequireProperty("L", "p")
	g.SetValidator(s)
	if err := g.SetNodeLabel("n", "L"); err != nil {
		t.Fatalf("SetNodeLabel: %v", err)
	}
	if err := g.ValidateNode("n"); !errors.Is(err, schema.ErrMissingRequired) {
		t.Fatalf("ValidateNode of a node without its required property: %v, want ErrMissingRequired", err)
	}
	for {
		v := randgen.PropertyValue(r, nil, 32)
		if v.Kind() == k {
			continue
		}
		if err := g.SetNodeProperty("n", "p", v); !errors.Is(err, schema.ErrTypeMismatch) {
			t.Fatalf("SetNodeProperty of kind %d on a key declared %d: %v, want ErrTypeMismatch", v.Kind(), k, err)
		}
		if got, ok := g.GetNodeProperty("n", "p"); ok {
			t.Fatalf("the refused write left %s", render(got))
		}
		break
	}
	v := randgen.PropertyValue(r, []lpg.PropertyKind{k}, 32)
	if err := g.SetNodeProperty("n", "p", v); err != nil {
		t.Fatalf("SetNodeProperty of the declared kind %d: %v", k, err)
	}
	if err := g.ValidateNode("n"); err != nil {
		t.Fatalf("ValidateNode once the required property is set: %v", err)
	}
	if got, ok := g.GetNodeProperty("n", "p"); !ok || !sameValue(got, v) {
		t.Fatalf("property reads %s (%v), wrote %s", render(got), ok, render(v))
	}
}
