package perf

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/script"
)

func TestMain(m *testing.M) { goleak.VerifyTestMain(m) }

// ---- harness ----

// memSink keeps every record, as the reports of #3238 will.
type memSink struct {
	mu      sync.Mutex
	recs    []Record
	clears  int
	failAt  int // Emit fails on this record number (1-based) when > 0
	emitted int
}

func (s *memSink) Emit(r Record) error { //nolint:gocritic // hugeParam: Sink.Emit takes a Record by value by contract
	s.mu.Lock()
	defer s.mu.Unlock()
	s.emitted++
	if s.failAt > 0 && s.emitted == s.failAt {
		return errors.New("sink full")
	}
	if r.Latency != nil { // valid only during Emit: keep a copy
		r.Latency = r.Latency.Clone()
	}
	s.recs = append(s.recs, r)
	return nil
}

func (s *memSink) ClearStats() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recs, s.clears = nil, s.clears+1
	return nil
}

func (s *memSink) byTask(prefix string) []Record {
	var out []Record
	for i := range s.recs {
		if strings.HasPrefix(s.recs[i].Task, prefix) {
			out = append(out, s.recs[i])
		}
	}
	return out
}

// funcTask adapts closures to Task; nil hooks do nothing.
type funcTask struct {
	setup func(context.Context, *RunContext) error
	do    func(context.Context, *RunContext, Worker) (Result, error)
}

func (f *funcTask) Setup(ctx context.Context, rc *RunContext) error {
	if f.setup == nil {
		return nil
	}
	return f.setup(ctx, rc)
}

func (f *funcTask) Do(ctx context.Context, rc *RunContext, w Worker) (Result, error) {
	return f.do(ctx, rc, w)
}

func (f *funcTask) Teardown(context.Context, *RunContext, Result) error { return nil }

// source is an exhaustible, rewindable input of items 1..n.
type source struct {
	n, next int64
	closed  bool
}

func (s *source) Rewind() error { s.next = 0; return nil }
func (s *source) Close() error  { s.closed = true; return nil }

// logState records its Close and Erase calls in a shared log.
type logState struct {
	id  string
	log *[]string
}

func (l *logState) Close() error { *l.log = append(*l.log, "close "+l.id); return nil }
func (l *logState) Erase() error { *l.log = append(*l.log, "erase "+l.id); return nil }

var (
	errBoom     = errors.New("boom")
	errExpected = errors.New("expected miss")
)

// fixture is a registry of mock tasks ported from Lucene's
// TestPerfTasksLogic (CreateIndex, AddDoc, CloseIndex, CountingSearchTest).
type fixture struct {
	reg      *Registry
	srcKey   StateKey[*source]
	closeLog []string
	cancel   context.CancelFunc
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{reg: NewRegistry(), srcKey: NewStateKey[*source]("source")}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(f.reg.RegisterProperty(ParamSpec{Name: "docs.count", Kind: KindInt, Default: "20"}))
	must(f.reg.RegisterProperty(ParamSpec{Name: "n", Kind: KindInt, Default: "1"}))
	one := func(Params) (Task, error) {
		return &funcTask{do: func(context.Context, *RunContext, Worker) (Result, error) { return Result{Count: 1, Digest: 1}, nil }}, nil
	}
	must(f.reg.Register(&TaskType{Name: "Tick", Unit: "op", New: one}))
	must(f.reg.Register(&TaskType{Name: "Open", Unit: "op", Params: []ParamSpec{{Name: "id", Kind: KindString, Default: "x"}},
		New: func(p Params) (Task, error) {
			id, err := p.Str("id")
			if err != nil {
				return nil, err
			}
			key := NewStateKey[*logState](id)
			return &funcTask{do: func(_ context.Context, rc *RunContext, _ Worker) (Result, error) {
				return Result{Count: 1}, key.Put(rc, &logState{id: id, log: &f.closeLog})
			}}, nil
		}}))
	must(f.reg.Register(&TaskType{Name: "Close", Unit: "op", New: one}))
	must(f.reg.Register(&TaskType{Name: "Add", Unit: "doc", New: func(Params) (Task, error) {
		return &funcTask{
			setup: func(_ context.Context, rc *RunContext) error {
				if _, ok := f.srcKey.Get(rc); ok {
					return nil
				}
				n, err := rc.PropInt("docs.count")
				if err != nil {
					return err
				}
				s := &source{n: n}
				rc.RegisterInput(s)
				return f.srcKey.Put(rc, s)
			},
			do: func(_ context.Context, rc *RunContext, _ Worker) (Result, error) {
				s, _ := f.srcKey.Get(rc)
				if s.next >= s.n {
					return Result{}, ErrExhausted
				}
				s.next++
				return Result{Count: 1, Digest: uint64(s.next)}, nil
			},
		}, nil
	}}))
	must(f.reg.Register(&TaskType{Name: "Fail", Unit: "op", Params: []ParamSpec{{Name: "round", Kind: KindInt, Required: true}},
		New: func(p Params) (Task, error) {
			at, err := p.Int("round")
			if err != nil {
				return nil, err
			}
			return &funcTask{do: func(_ context.Context, rc *RunContext, _ Worker) (Result, error) {
				if int64(rc.Round()) == at {
					return Result{}, fmt.Errorf("query: %w", errBoom)
				}
				return Result{Count: 1}, nil
			}}, nil
		}}))
	must(f.reg.Register(&TaskType{Name: "Flaky", Unit: "op", Expected: []error{errExpected}, New: func(Params) (Task, error) {
		var i int
		return &funcTask{do: func(context.Context, *RunContext, Worker) (Result, error) {
			i++
			if i%2 == 0 {
				return Result{}, fmt.Errorf("lookup: %w", errExpected)
			}
			return Result{Count: 1}, nil
		}}, nil
	}}))
	must(f.reg.Register(&TaskType{Name: "CancelAt", Unit: "op", Params: []ParamSpec{{Name: "n", Kind: KindInt, Required: true}},
		New: func(p Params) (Task, error) {
			at, _ := p.Int("n")
			var i int64
			return &funcTask{do: func(context.Context, *RunContext, Worker) (Result, error) {
				i++
				if i == at {
					f.cancel()
				}
				return Result{Count: 1}, nil
			}}, nil
		}}))
	return f
}

func (f *fixture) bind(t *testing.T, src string) *Plan {
	t.Helper()
	s, err := script.Parse("t.bench", strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}
	p, err := Bind(s, f.reg)
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	return p
}

func (f *fixture) run(t *testing.T, src string) (*memSink, error) {
	t.Helper()
	sink := &memSink{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.cancel = cancel
	var e Engine
	return sink, e.Run(ctx, f.bind(t, src), sink)
}

func (f *fixture) mustRun(t *testing.T, src string) *memSink {
	t.Helper()
	sink, err := f.run(t, src)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return sink
}

func one(t *testing.T, recs []Record, what string) Record {
	t.Helper()
	if len(recs) != 1 {
		t.Fatalf("%s: %d records, want 1", what, len(recs))
	}
	return recs[0]
}

// ---- tests ported from TestPerfTasksLogic ----

// TestDisableCounting ports testDisableCounting: a disabled item ("-") keeps
// its "-" in its name and counts nothing. Rounds mixes docs (Add) and ops
// (Open, Close), so, unlike Lucene's 20 + 2n, it carries no count at all
// (audit D5 of rmp #3284); a single-unit enclosing sequence counts 20 + 2n.
func TestDisableCounting(t *testing.T) {
	t.Parallel()
	for _, disable := range []bool{true, false} {
		t.Run(fmt.Sprint("disable=", disable), func(t *testing.T) {
			t.Parallel()
			dis, n := "", int64(1)
			if disable {
				dis, n = "-", 0
			}
			src := "docs.count = 20\n---\n{ \"Rounds\"\n  ResetSystem(erase: true)\n  " + dis + "Open\n" +
				"  { \"AddDocs\" Add > : *\n  " + dis + "  Close\n}\n" +
				"{ \"Ops\" " + dis + "Open { \"Ticks\" Tick } : 20 " + dis + "Close }\n"
			sink := newFixture(t).mustRun(t, src)
			if r := one(t, sink.byTask("Rounds"), "Rounds"); r.Unit != "" || r.Count != 0 {
				t.Errorf("Rounds unit %q count %d, want a mixed-unit record without a count", r.Unit, r.Count)
			}
			if r := one(t, sink.byTask("Ops"), "Ops"); r.Unit != "op" || r.Count != 20+2*n {
				t.Errorf("Ops unit %q count %d, want op and %d", r.Unit, r.Count, 20+2*n)
			}
			for _, name := range []string{dis + "Open", dis + "Close"} {
				var rs []Record
				for _, r := range sink.recs {
					if r.Task == name {
						rs = append(rs, r)
					}
				}
				if len(rs) != 2 || rs[0].Count != n || rs[0].Disabled != disable {
					t.Errorf("%s: %d records, count %d disabled %v; want 2 records of count %d", name, len(rs), rs[0].Count, rs[0].Disabled, n)
				}
			}
			add := one(t, sink.byTask("AddDocs"), "AddDocs")
			if add.Count != 20 || add.Latency == nil || add.Latency.Count() != 20 {
				t.Errorf("AddDocs count %d latency %v, want 20 and 20 samples", add.Count, add.Latency)
			}
			if got := len(sink.recs); got != 4+24 {
				t.Errorf("%d records, want 28 (Open, AddDocs, Close, Rounds; Open, Ticks, 20 Ticks, Close, Ops)", got)
			}
		})
	}
}

func TestExhaustionStopsAtSourceSize(t *testing.T) {
	t.Parallel()
	sink := newFixture(t).mustRun(t, "docs.count = 7\n---\n{ \"E\" Add } : *\n")
	adds := sink.byTask("Add")
	if len(adds) != 7 {
		t.Fatalf("%d Add records, want 7", len(adds))
	}
	e := one(t, sink.byTask("E"), "E")
	if e.Count != 7 || e.Digest != 1+2+3+4+5+6+7 || e.Latency != nil {
		t.Fatalf("E count %d digest %d latency %v, want 7, 28, nil", e.Count, e.Digest, e.Latency)
	}
	for i, r := range adds {
		if r.Path != "E/Add" || r.Count != 1 || r.Digest != uint64(i+1) {
			t.Fatalf("Add record %d = %+v", i, r)
		}
	}

	// An execution interrupted by exhaustion emits no record: 3 whole pairs,
	// and the seventh Add is recorded but its pair is not.
	sink = newFixture(t).mustRun(t, "docs.count = 7\n---\n{ \"Outer\" { \"Pair\" Add Add } } : *\n")
	if p := sink.byTask("Pair"); len(p) != 3 || len(sink.byTask("Add")) != 7 {
		t.Fatalf("%d Pair and %d Add records, want 3 and 7", len(p), len(sink.byTask("Add")))
	}
	if o := one(t, sink.byTask("Outer"), "Outer"); o.Count != 6 {
		t.Fatalf("Outer count %d, want 6", o.Count)
	}

	// Exhaustion outside ": *" is a failure.
	_, err := newFixture(t).run(t, "docs.count = 2\n---\n{ \"S\" Add } : 3\n")
	var te *TaskError
	if !errors.As(err, &te) || !errors.Is(err, ErrExhausted) || te.Path != "S/Add" {
		t.Fatalf("exhaustion outside ': *': %v", err)
	}
}

func TestNestedRepetitionMultipliesExactly(t *testing.T) {
	t.Parallel()
	sink := newFixture(t).mustRun(t, "{ \"O\" { \"I\" Tick } : 3 } : 4\n")
	if got := len(sink.byTask("Tick")); got != 12 {
		t.Fatalf("%d Tick records, want 12", got)
	}
	inner := sink.byTask("I")
	if len(inner) != 4 {
		t.Fatalf("%d I records, want 4", len(inner))
	}
	for _, r := range inner {
		if r.Count != 3 || r.Path != "O/I" {
			t.Fatalf("I record %+v, want count 3 at O/I", r)
		}
	}
	o := one(t, sink.byTask("O"), "O")
	if o.Count != 12 || o.Digest != 12 {
		t.Fatalf("O count %d digest %d, want 12, 12", o.Count, o.Digest)
	}
	// Run numbers follow start order: a sequence starts before its children.
	if o.RunNum != 0 || inner[0].RunNum != 1 {
		t.Fatalf("run numbers O=%d I0=%d, want 0 and 1", o.RunNum, inner[0].RunNum)
	}
	for _, r := range sink.recs {
		if r.Overlap != 0 || r.Worker != 0 || r.ElapsedNs < 0 {
			t.Fatalf("serial record %+v: want overlap 0, worker 0", r)
		}
	}
}

func TestSweepAndPropertyCountFollowRounds(t *testing.T) {
	t.Parallel()
	sink := newFixture(t).mustRun(t, "n = sweep(n: 2, 5)\n---\n{ \"R\" { \"P\" Tick } : ${n} NewRound } : 3\n")
	p := sink.byTask("P")
	if len(p) != 3 || p[0].Count != 2 || p[1].Count != 5 || p[2].Count != 2 {
		t.Fatalf("P records %+v, want counts 2, 5, 2", p)
	}
	for i, r := range p {
		if r.Round != i {
			t.Fatalf("P record %d tagged round %d", i, r.Round)
		}
	}
	if r := one(t, sink.byTask("R"), "R"); r.Count != 9 || r.Round != 0 {
		t.Fatalf("R count %d round %d, want 9, 0", r.Count, r.Round)
	}
}

func TestNoChildRecordsYieldsOnlyTheEnclosingRecord(t *testing.T) {
	t.Parallel()
	sink := newFixture(t).mustRun(t, "{ \"S\" Tick { Tick Tick } > : 5\n")
	s := one(t, sink.recs, "all records")
	if s.Task != "S" || s.Count != 15 {
		t.Fatalf("record %+v, want S with count 15", s)
	}
	// Ten direct-child executions: five Tick, five inner sequences.
	if s.Latency == nil || s.Latency.Count() != 10 {
		t.Fatalf("latency %v, want 10 samples", s.Latency)
	}

	sink = newFixture(t).mustRun(t, "latency.every = 3\n---\n{ \"S\" Tick > : 10\n")
	// Executions 0, 3, 6 and 9 of ten are timed.
	if s := one(t, sink.recs, "every=3"); s.Latency.Count() != 4 {
		t.Fatalf("latency.every=3 sampled %d of 10, want 4", s.Latency.Count())
	}
}

func TestBindFailsNamingTheKey(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cases := []struct {
		name, src string
		sentinel  error
		mention   []string
	}{
		{"unknown task", "Nope", ErrUnknownTask, []string{`"Nope"`, "Tick", "NewRound"}},
		{"unknown parameter", "Tick(x: 1)", ErrUnknownParam, []string{`"x"`, `"Tick"`}},
		{"unknown control parameter", "NewRound(x: 1)", ErrUnknownParam, []string{`"x"`}},
		{"unknown property", "foo.bar = 1\n---\nTick", ErrUnknownProperty, []string{`"foo.bar"`, "docs.count", PropRecordsMax}},
		{"unknown repetition property", "{ Tick } : ${missing}", ErrUnknownProperty, []string{`"missing"`}},
		{"wrong parameter type", `Fail(round: "2")`, ErrInvalidValue, []string{`"round"`}},
		{"missing required parameter", "Fail", ErrInvalidValue, []string{`"round"`}},
		{"wrong property type", "docs.count = many\n---\nTick", ErrInvalidValue, []string{`"docs.count"`}},
		{"invalid engine property", "records.max = 0\n---\nTick", ErrInvalidValue, []string{PropRecordsMax}},
		{"parallel exhaust", "[ Tick ] : *", ErrInvalidValue, []string{"': *'"}},
		{"parallel too wide", "parallel.max = 8\n---\n[ Tick Tick ] : 5", ErrInvalidValue, []string{PropParallelMax, "5×2"}},
		{"sweep width too wide", "parallel.max = 8\nn = sweep(n: 1, 9)\n---\n[ Tick ] : ${n}", ErrInvalidValue, []string{PropParallelMax, "9×1"}},
		{"control in parallel", "[ NewRound ]", ErrInvalidValue, []string{"NewRound", "parallel"}},
		{"control in background", "{ ClearStats } &", ErrInvalidValue, []string{"ClearStats", "background"}},
		{"bad seed", "seed = -1\n---\nTick", ErrInvalidValue, []string{PropSeed}},
		{"exhaust without work", "{ NewRound } : *", ErrInvalidValue, []string{"': *'"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, err := script.Parse("b.bench", strings.NewReader(c.src))
			if err != nil {
				t.Fatal(err)
			}
			_, err = Bind(s, f.reg)
			var se *script.Error
			if !errors.Is(err, c.sentinel) || !errors.As(err, &se) || se.Name != "b.bench" || se.Line == 0 {
				t.Fatalf("Bind(%q) = %v, want positioned error wrapping %v", c.src, err, c.sentinel)
			}
			for _, m := range c.mention {
				if !strings.Contains(err.Error(), m) {
					t.Errorf("error %q does not mention %s", err, m)
				}
			}
		})
	}
}

func TestTaskErrorAbortsWithPathAndRound(t *testing.T) {
	t.Parallel()
	sink, err := newFixture(t).run(t, "{ \"R\" { \"Body\" Fail(round: 2) } NewRound } : 5\n")
	var te *TaskError
	if !errors.As(err, &te) || !errors.Is(err, errBoom) {
		t.Fatalf("Run = %v, want *TaskError wrapping errBoom", err)
	}
	if te.Path != "R/Body/Fail(round: 2)" || te.Round != 2 || te.Worker != 0 || te.Phase != "do" {
		t.Fatalf("TaskError %+v", te)
	}
	for _, m := range []string{"R/Body/Fail(round: 2)", "round 2", "worker 0"} {
		if !strings.Contains(err.Error(), m) {
			t.Errorf("error %q does not mention %s", err, m)
		}
	}
	if got := len(sink.byTask("Fail")); got != 2 {
		t.Fatalf("%d Fail records before the abort, want 2", got)
	}
}

func TestExpectedErrorIsCounted(t *testing.T) {
	t.Parallel()
	sink := newFixture(t).mustRun(t, "{ \"F\" Flaky } : 4\n")
	fl := sink.byTask("Flaky")
	if len(fl) != 4 || fl[1].Expected != 1 || fl[0].Expected != 0 {
		t.Fatalf("Flaky records %+v", fl)
	}
	var seqRecs []Record
	for i := range sink.recs {
		if sink.recs[i].Task == "F" {
			seqRecs = append(seqRecs, sink.recs[i])
		}
	}
	if f := one(t, seqRecs, "F"); f.Expected != 2 || f.Count != 2 {
		t.Fatalf("F expected %d count %d, want 2 and 2", f.Expected, f.Count)
	}
}

func TestResetSystemClosesStatesInReverseOrder(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.mustRun(t, `Open(id: "A") Open(id: "B") Open(id: "C") ResetSystem(erase: true) Open(id: "D") ResetSystem Open(id: "E")`)
	want := []string{"close C", "erase C", "close B", "erase B", "close A", "erase A", "close D", "close E"}
	if !slices.Equal(f.closeLog, want) {
		t.Fatalf("close log %v, want %v (the last state is closed when the run ends)", f.closeLog, want)
	}
}

func TestResetInputsRewinds(t *testing.T) {
	t.Parallel()
	sink := newFixture(t).mustRun(t, "docs.count = 3\n---\n{ \"R\" ResetInputs { \"E\" Add > : * NewRound } : 3\n")
	es := sink.byTask("E")
	if len(es) != 3 {
		t.Fatalf("%d E records, want 3", len(es))
	}
	for i, e := range es {
		if e.Count != 3 || e.Digest != 6 || e.Round != i {
			t.Fatalf("E round %d: count %d digest %d, want 3 and 6", e.Round, e.Count, e.Digest)
		}
	}
}

func TestRecordLimit(t *testing.T) {
	t.Parallel()
	sink, err := newFixture(t).run(t, "records.max = 10\n---\n{ Tick } : 20\n")
	if !errors.Is(err, ErrRecordLimit) || len(sink.recs) != 10 {
		t.Fatalf("Run = %v with %d records, want ErrRecordLimit after 10", err, len(sink.recs))
	}
	sink = newFixture(t).mustRun(t, "records.max = 10\n---\n{ Tick } : 8 ClearStats { \"After\" Tick } : 8\n")
	if sink.clears != 1 || len(sink.recs) != 9 {
		t.Fatalf("ClearStats: %d clears and %d records, want 1 and 9", sink.clears, len(sink.recs))
	}
}

func TestCancelStopsAfterTheCurrentExecution(t *testing.T) {
	t.Parallel()
	sink, err := newFixture(t).run(t, "{ CancelAt(n: 3) } : 10\n")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v, want context.Canceled", err)
	}
	if got := len(sink.byTask("CancelAt")); got != 3 {
		t.Fatalf("%d records, want 3 (the cancelling execution completes)", got)
	}
}

func TestSinkErrorAborts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	sink := &memSink{failAt: 2}
	var e Engine
	if err := e.Run(context.Background(), f.bind(t, "{ Tick } : 5"), sink); err == nil || len(sink.recs) != 1 {
		t.Fatalf("Run = %v with %d records, want a sink error after 1", err, len(sink.recs))
	}
}

func TestPlanRunsRepeatably(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	p := f.bind(t, "docs.count = 5\n---\n{ \"E\" Add > : *\n")
	var e Engine
	for i := range 2 {
		sink := &memSink{}
		if err := e.Run(context.Background(), p, sink); err != nil {
			t.Fatal(err)
		}
		if r := one(t, sink.recs, "E"); r.Count != 5 {
			t.Fatalf("run %d: count %d, want 5 (fresh state per run)", i, r.Count)
		}
	}
}

func TestRegistryRejectsInvalidTypes(t *testing.T) {
	t.Parallel()
	newTask := func(Params) (Task, error) { return &funcTask{}, nil }
	r := NewRegistry()
	bad := []TaskType{
		{Name: "1x", Unit: "op", New: newTask},
		{Name: "NewRound", Unit: "op", New: newTask},
		{Name: "NoUnit", New: newTask},
		{Name: "NoNew", Unit: "op"},
		{Name: "BadDefault", Unit: "op", New: newTask, Params: []ParamSpec{{Name: "k", Kind: KindInt, Default: "x"}}},
		{Name: "DupParam", Unit: "op", New: newTask, Params: []ParamSpec{{Name: "k", Kind: KindInt}, {Name: "k", Kind: KindInt}}},
	}
	for i := range bad {
		if err := r.Register(&bad[i]); err == nil {
			t.Errorf("Register(%q) accepted an invalid type", bad[i].Name)
		}
	}
	if err := r.Register(&TaskType{Name: "Ok", Unit: "op", New: newTask}); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(&TaskType{Name: "Ok", Unit: "op", New: newTask}); err == nil {
		t.Error("duplicate registration accepted")
	}
	if err := r.RegisterProperty(ParamSpec{Name: PropRecordsMax, Kind: KindInt}); err == nil {
		t.Error("engine property re-declared")
	}
}

// TestExportedTypesStateConcurrency checks the CLAUDE.md mandate that every
// exported type's godoc states its concurrency contract.
func TestExportedTypesStateConcurrency(t *testing.T) {
	t.Parallel()
	for _, dir := range []string{".", "script", "stats", "feed", "fixture", "report", "cli", "perftest", "tasks/selftest"} {
		fset := token.NewFileSet()
		matches, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range matches {
			if strings.HasSuffix(path, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
			if err != nil {
				t.Fatal(err)
			}
			for _, decl := range f.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.TYPE {
					continue
				}
				for _, spec := range gd.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok || !ts.Name.IsExported() {
						continue
					}
					doc := ts.Doc
					if doc == nil {
						doc = gd.Doc
					}
					if doc == nil || !strings.Contains(strings.ToLower(doc.Text()), "concurren") {
						t.Errorf("%s: exported type %s does not state its concurrency contract", path, ts.Name.Name)
					}
				}
			}
		}
	}
}

// TestVariableRecords: background items, timed sequences, everything beneath
// them and every sequence that sums them are marked variable; other records
// are not.
func TestVariableRecords(t *testing.T) {
	t.Parallel()
	sink := newFixture(t).mustRun(t, `Tick
{ "Outer"
  { "Fixed" Tick } : 2
  { "Timed" Tick } : 2ms
  { "Bg" Tick } : 3 &
}
{ "Plain" Tick }
`)
	want := map[string]bool{
		"Tick": false, "Outer/Fixed": false, "Outer/Fixed/Tick": false, "Plain": false, "Plain/Tick": false,
		"Outer": true, "Outer/Timed": true, "Outer/Timed/Tick": true, "Outer/Bg": true, "Outer/Bg/Tick": true,
	}
	seen := map[string]bool{}
	for i := range sink.recs {
		r := &sink.recs[i]
		w, ok := want[r.Path]
		if !ok {
			t.Fatalf("unexpected record %s", r.Path)
		}
		if r.Variable != w {
			t.Errorf("%s: Variable = %v, want %v", r.Path, r.Variable, w)
		}
		seen[r.Path] = true
	}
	for p := range want {
		// How many executions a background or timed item starts depends on
		// scheduling (that is why it is variable), so its children may have
		// no record on a loaded host.
		if !seen[p] && p != "Outer/Timed/Tick" && p != "Outer/Bg" && p != "Outer/Bg/Tick" {
			t.Errorf("no record of %s", p)
		}
	}
}
