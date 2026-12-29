package readfail_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/readfail"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestMain(m *testing.M) { testfw.Main(m) }

type view struct{ err atomic.Pointer[error] }

func (v *view) Err() error {
	if p := v.err.Load(); p != nil {
		return *p
	}
	return nil
}

type name struct{}

// TestContextReportsTheReadFailure: the failure is the error of the statement's context and of
// its workers' contexts, through values added to them, and comes before a cancellation.
func TestContextReportsTheReadFailure(t *testing.T) {
	testfw.Begin(t)
	v := &view{}
	parent, end := context.WithCancel(context.WithValue(t.Context(), name{}, "n"))
	defer end()
	ctx := new(readfail.Statement).Bind(parent, v)
	worker, stop := readfail.WithCancel(ctx)
	defer stop()
	labelled := context.WithValue(worker, name{}, "w")
	nested, stopNested := readfail.WithCancel(labelled)
	defer stopNested()
	all := []context.Context{ctx, worker, labelled, nested}
	for i, c := range all {
		if c.Err() != nil {
			t.Fatalf("context %d: %v before anything happened", i, c.Err())
		}
	}
	if ctx.Value(name{}) != "n" || nested.Value(name{}) != "w" {
		t.Error("a value of the parent is lost")
	}
	stopNested()
	if !errors.Is(nested.Err(), context.Canceled) || worker.Err() != nil {
		t.Errorf("after the inner cancellation: %v and %v", nested.Err(), worker.Err())
	}
	failed := errors.New("read failed")
	v.err.Store(&failed)
	for i, c := range all {
		if !errors.Is(c.Err(), failed) {
			t.Errorf("context %d after the failed read: %v", i, c.Err())
		}
	}
	end()
	<-worker.Done()
	if !errors.Is(worker.Err(), failed) {
		t.Errorf("after both: %v", worker.Err())
	}
}

// TestContextWithoutSource: no view, no change.
func TestContextWithoutSource(t *testing.T) {
	testfw.Begin(t)
	if ctx := t.Context(); new(readfail.Statement).Bind(ctx, nil) != ctx {
		t.Error("the context changed")
	}
	c, cancel := readfail.WithCancel(t.Context())
	cancel()
	if !errors.Is(c.Err(), context.Canceled) {
		t.Error(c.Err())
	}
}

// TestEnded: the context has ended, with the error it was given.
func TestEnded(t *testing.T) {
	testfw.Begin(t)
	failed := errors.New("read failed")
	ctx := readfail.Ended(failed)
	<-ctx.Done()
	if !errors.Is(ctx.Err(), failed) {
		t.Error(ctx.Err())
	}
}
