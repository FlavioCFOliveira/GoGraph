package exprseam

import (
	"strings"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
)

// exprseam_test.go — the seam's programming-error contract. The happy path is
// exercised by the cypher/expr and cypher tests that bind expressions. This test
// binary does not link cypher/expr, so the registrations start empty. The test
// mutates package state and is therefore not parallel.

type fakeLayout struct{ probe *atomic.Int64 }

func mustPanic(t *testing.T, want string, f func()) {
	t.Helper()
	defer func() {
		t.Helper()
		msg, _ := recover().(string)
		if !strings.Contains(msg, want) {
			t.Fatalf("panic %q, want one containing %q", msg, want)
		}
	}()
	f()
}

func TestBind_Contract(t *testing.T) {
	saved := bind
	bind = nil
	t.Cleanup(func() { bind = saved })

	v := &ast.Variable{Name: "a"}
	mustPanic(t, "no binder registered", func() { Bind(v, &fakeLayout{}) })

	RegisterBind(func(e ast.Expression, _ *fakeLayout) ast.Expression { return e })
	if got := Bind(v, &fakeLayout{}); got != v {
		t.Fatalf("Bind = %v, want the registered binder's result", got)
	}
	mustPanic(t, "no binder registered", func() { Bind(v, new(int)) })
	mustPanic(t, "called twice", func() {
		RegisterBind(func(e ast.Expression, _ *fakeLayout) ast.Expression { return e })
	})
}

func TestSetIndexProbe_Contract(t *testing.T) {
	saved := indexProbe
	indexProbe = nil
	t.Cleanup(func() { indexProbe = saved })

	var c atomic.Int64
	mustPanic(t, "no index probe registered", func() { SetIndexProbe(&fakeLayout{}, &c) })

	RegisterIndexProbe(func(l *fakeLayout, c *atomic.Int64) { l.probe = c })
	l := &fakeLayout{}
	SetIndexProbe(l, &c)
	if l.probe != &c {
		t.Fatal("SetIndexProbe did not reach the registered setter")
	}
	mustPanic(t, "no index probe registered", func() { SetIndexProbe(new(int), &c) })
	mustPanic(t, "called twice", func() {
		RegisterIndexProbe(func(*fakeLayout, *atomic.Int64) {})
	})
}
