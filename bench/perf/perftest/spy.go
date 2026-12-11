package perftest

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/cli"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/report"
	"github.com/FlavioCFOliveira/GoGraph/internal/testbin"
)

// Wrap returns a registry holding every property and task type of reg, each
// task type's constructor wrapped: every task it builds is passed to wrap
// with its type, and wrap's result runs instead. The returned task should
// implement perf.WorkerSetup and perf.Verifier exactly when the engine is to
// call them; Forward is a wrapper base that keeps the inner task's behaviour.
func Wrap(reg *perf.Registry, wrap func(tt *perf.TaskType, t perf.Task) perf.Task) (*perf.Registry, error) {
	out := perf.NewRegistry()
	have := out.PropertyNames()
	for _, p := range reg.Properties() {
		if slices.Contains(have, p.Name) {
			continue // an engine property every registry declares
		}
		if err := out.RegisterProperty(p); err != nil {
			return nil, err
		}
	}
	types := reg.Types()
	for i := range types {
		inner := types[i].New
		c := types[i]
		c.New = func(p perf.Params) (perf.Task, error) {
			t, err := inner(p)
			if err != nil || t == nil {
				return t, err
			}
			return wrap(&c, t), nil
		}
		if err := out.Register(&c); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Forward is a perf.Task, perf.WorkerSetup and perf.CountingVerifier that
// forwards to Inner with the engine's semantics: SetupWorker calls the inner
// SetupWorker when Inner has one and its Setup otherwise; Verify calls the
// inner Verify when Inner has one and keeps Do's digest otherwise;
// VerifyCount calls the inner VerifyCount when Inner has one and otherwise
// keeps Do's count with Verify's digest. Embed it to observe a task without
// changing what it does; a wrapper that overrides Verify must override
// VerifyCount too, because the engine calls VerifyCount.
//
// Concurrency: as for perf.Task.
type Forward struct {
	Inner perf.Task
}

var (
	_ perf.WorkerSetup      = Forward{}
	_ perf.CountingVerifier = Forward{}
)

// Setup implements perf.Task.
func (f Forward) Setup(ctx context.Context, rc *perf.RunContext) error { return f.Inner.Setup(ctx, rc) }

// SetupWorker implements perf.WorkerSetup.
func (f Forward) SetupWorker(ctx context.Context, rc *perf.RunContext, w perf.Worker) error {
	if ws, ok := f.Inner.(perf.WorkerSetup); ok {
		return ws.SetupWorker(ctx, rc, w)
	}
	return f.Inner.Setup(ctx, rc)
}

// Do implements perf.Task.
func (f Forward) Do(ctx context.Context, rc *perf.RunContext, w perf.Worker) (perf.Result, error) {
	return f.Inner.Do(ctx, rc, w)
}

// Verify implements perf.Verifier.
func (f Forward) Verify(ctx context.Context, rc *perf.RunContext, w perf.Worker, res perf.Result) (uint64, error) {
	if v, ok := f.Inner.(perf.Verifier); ok {
		return v.Verify(ctx, rc, w, res)
	}
	return res.Digest, nil
}

// VerifyCount implements perf.CountingVerifier.
func (f Forward) VerifyCount(ctx context.Context, rc *perf.RunContext, w perf.Worker, res perf.Result) (int64, uint64, error) {
	if cv, ok := f.Inner.(perf.CountingVerifier); ok {
		return cv.VerifyCount(ctx, rc, w, res)
	}
	d, err := f.Verify(ctx, rc, w, res)
	return res.Count, d, err
}

// Teardown implements perf.Task.
func (f Forward) Teardown(ctx context.Context, rc *perf.RunContext, res perf.Result) error {
	return f.Inner.Teardown(ctx, rc, res)
}

// Digests are the digests and counts one task type's executions produced: Do
// is the digest each measured Do returned, Verify what the unmeasured Verify
// supplied (the recorded digest); DoCount is the count each Do returned,
// Count the recorded count (perf.CountingVerifier's, else Do's), in
// execution order per worker.
//
// Digests is plain data once Spy's run has ended, then safe for concurrent
// reads; it must not be read while that run is in progress.
type Digests struct {
	Do, Verify     []uint64
	DoCount, Count []int64
}

// Spied collects, per task type name, the digests of every execution of a
// registry built by Spy. Its methods are safe for concurrent use.
type Spied struct {
	mu sync.Mutex
	m  map[string]*Digests
}

// Of returns the digests recorded for task type name (nil: none ran).
func (s *Spied) Of(name string) *Digests {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[name]
}

func (s *Spied) add(name string, do, verify uint64, doCount, count int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.m[name]
	if d == nil {
		d = &Digests{}
		s.m[name] = d
	}
	d.Do, d.Verify = append(d.Do, do), append(d.Verify, verify)
	d.DoCount, d.Count = append(d.DoCount, doCount), append(d.Count, count)
}

// Spy returns a registry equal to reg whose tasks record, per execution, the
// digest and count Do returned and the digest and count Verify supplied (Wrap
// with Forward).
func Spy(reg *perf.Registry) (*perf.Registry, *Spied, error) {
	s := &Spied{m: make(map[string]*Digests)}
	out, err := Wrap(reg, func(tt *perf.TaskType, t perf.Task) perf.Task {
		return &spyTask{Forward: Forward{Inner: t}, name: tt.Name, s: s}
	})
	return out, s, err
}

type spyTask struct {
	Forward
	name string
	s    *Spied
	do   perf.Result
}

func (t *spyTask) Do(ctx context.Context, rc *perf.RunContext, w perf.Worker) (perf.Result, error) {
	res, err := t.Inner.Do(ctx, rc, w)
	t.do = res
	return res, err
}

func (t *spyTask) VerifyCount(ctx context.Context, rc *perf.RunContext, w perf.Worker, res perf.Result) (int64, uint64, error) {
	c, d, err := t.Forward.VerifyCount(ctx, rc, w, res)
	if err == nil {
		t.s.add(t.name, t.do.Digest, d, t.do.Count, c)
	}
	return c, d, err
}

// RunRegistry runs script as gograph-bench run does, in-process, but bound to
// reg (cli.Load, with data.dir set to t.TempDir() and one -set per override,
// outputs in a fresh testbin directory, which it returns). It fails the test
// on any error.
func RunRegistry(t testing.TB, reg *perf.Registry, script string, overrides ...string) string {
	t.Helper()
	data, out := t.TempDir(), filepath.Join(testbin.TempDir(t), "out")
	s, src, plan, err := cli.Load(reg, script, append(slices.Clone(overrides), fixture.PropDataDir+"="+data))
	if err != nil {
		t.Fatalf("load %s: %v", script, err)
	}
	if err := os.MkdirAll(out, 0o750); err != nil {
		t.Fatal(err)
	}
	sink, err := report.NewSink(&report.Options{Dir: out, Script: s, Source: src, Plan: plan, DataDir: data, Stdout: io.Discard})
	if err != nil {
		t.Fatal(err)
	}
	var e perf.Engine
	runErr := e.Run(context.Background(), plan, sink)
	status := report.StatusOK
	if runErr != nil {
		status = report.StatusFailed
	}
	if err := errors.Join(runErr, sink.Close(status, runErr), fixture.Cleanup(data)); err != nil {
		t.Fatalf("run %s: %v", script, err)
	}
	return out
}
