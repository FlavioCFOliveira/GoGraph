// Package frontend is the Cypher front-end task family of the benchmark
// framework (rmp #3250): parsing, semantic analysis and planning, stage by
// stage, over the statement corpus harvested from the project's examples
// (cypher/parser/testdata/examples-corpus.json).
//
// Responsibility: measure the exported front-end stages of scripts/parse-lab.sh
// and verify each execution's output against a golden file. It does not
// execute statements (bench/perf/tasks/execution).
//
// Stages, each a task type drawing the next statement from the corpus feed:
//
//   - Parse — parser.ParseStatement (cypher/parser, cypher/parser/gen,
//     cypher/ast).
//   - Sema — sema.Analyse, sema.MapToBolt and sema.CollectParamNames on an AST
//     parsed once when the corpus state opens (cypher/sema).
//   - PrepareWarm — Engine.ExplainLogical (parse, sema and the cypher/ir plan,
//     rendered without execution) with the statement's plan guaranteed cached:
//     the corpus is compiled once, unmeasured, before the first warm execution
//     after a cold one.
//   - PrepareCold — the same call after Engine.ClearPlanCache in the
//     unmeasured setup, so every execution compiles. It is Serial
//     (perf.TaskType): Bind rejects it inside a parallel block, where a worker
//     would clear the cache under the others.
//
// Every planning stage fixes the plan-cache state it measures. An
// ExplainLogical stage "with the plan cache as it is" was removed (rmp #3277,
// R2): it ran the PrepareWarm/PrepareCold call cold in its first round and
// mostly warm afterwards, so its number depended on what ran before it.
//
// The exported API reaches statement preparation only through
// Engine.ExplainLogical, so the two planning stages include the rendering
// of the logical plan; the unexported compile path that
// cypher/prepare_lab_bench_test.go measures is not reachable from here.
//
// Verification (Lucene §11 #19): each execution's measured result carries a
// cheap digest naming the statement it processed; Teardown, outside the timed
// region, renders the stage's full output (the AST printed by ast.Print, the
// semantic verdict, the plan text or error) and checks its digest against
// bench/perf/scripts/frontend/corpus.golden.
//
// Concurrency: task instances are per worker (perf.Task). The corpus state is
// shared: its feed is read by distinct workers, its parsed ASTs are read-only,
// the engine is safe for concurrent use, and the warm/cold flag is an atomic
// with priming under a mutex.
package frontend

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/feed"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/cypher/sema"
)

// Defaults: the corpus and its golden file, relative to the module root.
const (
	DefaultCorpus = "cypher/parser/testdata/examples-corpus.json"
	DefaultGolden = "bench/perf/scripts/frontend/corpus.golden"
)

const modulePath = "module github.com/FlavioCFOliveira/GoGraph"

// ErrMismatch wraps every verification failure.
var ErrMismatch = errors.New("frontend: verification failed")

// Stage names, the golden file's columns.
const (
	stageParse = iota
	stageSema
	stagePlan
	nStages
)

// resolve returns path itself when absolute, else path joined to the module
// root found by walking up from the working directory.
func resolve(path string) (string, error) {
	if filepath.IsAbs(path) {
		return path, nil
	}
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		b, err := os.ReadFile(filepath.Join(dir, "go.mod")) //nolint:gosec // G304: walking up to the module root
		if err == nil && strings.HasPrefix(string(b), modulePath+"\n") {
			return filepath.Join(dir, path), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("frontend: %s: no %s above the working directory", path, modulePath)
		}
		dir = parent
	}
}

// hashString is FNV-1a 64.
func hashString(s string) uint64 {
	h := uint64(14695981039346656037)
	for i := range len(s) {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return h
}

// parsed is one corpus statement parsed once when the state opens.
type parsed struct {
	q    feed.Query
	node ast.Query
	mode parser.PlanMode
	err  error
}

// renderParse is the Parse stage's verified output.
func renderParse(node ast.Query, mode parser.PlanMode, err error) string {
	if err != nil {
		return "error: " + err.Error()
	}
	return strconv.Itoa(int(mode)) + "\n" + ast.Print(node)
}

// renderSema is the Sema stage's verified output: the scope errors, their
// Bolt mapping and the parameter names.
func renderSema(errs []sema.ScopeError, semErr *sema.SemanticError, names []string) string {
	var b strings.Builder
	for _, e := range errs {
		fmt.Fprintf(&b, "%s: %s\n", e.Kind, e.Message)
	}
	if semErr != nil {
		b.WriteString("bolt: " + semErr.Error() + "\n")
	}
	b.WriteString("params: " + strings.Join(names, ",") + "\n")
	return b.String()
}

// renderPlan is a planning stage's verified output.
func renderPlan(plan string, err error) string {
	if err != nil {
		return "error: " + err.Error()
	}
	return plan
}

// digests are one statement's golden stage digests.
type digests [nStages]uint64

// corpusSource are the parameters of FrontendCorpus that a corpusState was built from.
type corpusSource struct{ corpus, golden string }

// corpusInput is the input that FrontendCorpus registers: it rewinds the feed of the state in force.
type corpusInput struct {
	key perf.StateKey[*corpusState]
	rc  *perf.RunContext
}

// Rewind implements perf.Input.
func (i corpusInput) Rewind() error {
	s, ok := i.key.Get(i.rc)
	if !ok {
		return nil
	}
	return s.feed.Rewind()
}

// corpusState is the FrontendCorpus run state.
//
// Concurrency: see the package documentation.
type corpusState struct {
	from   corpusSource
	feed   *feed.List[feed.Query]
	byName map[string]*parsed
	golden map[string]digests
	gpath  string
	eng    *cypher.Engine

	primeMu sync.Mutex
	primed  atomic.Bool
}

// Close closes the engine.
func (s *corpusState) Close() error { return s.eng.Close() }

// prime compiles every corpus statement into the plan cache once, so the next
// PrepareWarm executions hit it.
func (s *corpusState) prime() {
	if s.primed.Load() {
		return
	}
	s.primeMu.Lock()
	defer s.primeMu.Unlock()
	if s.primed.Load() {
		return
	}
	for _, p := range s.byName {
		_, _ = s.eng.ExplainLogical(p.q.Text, nil) // a failing statement is cached with its error, which is what a warm run measures
	}
	s.primed.Store(true)
}

// check compares one stage's rendered output with the golden digest.
func (s *corpusState) check(name string, stage int, out string) error {
	want, ok := s.golden[name]
	if !ok {
		return fmt.Errorf("%w: statement %s has no entry in %s (regenerate with go test ./bench/perf/tasks/frontend -run TestUpdateGolden -update)", ErrMismatch, name, s.gpath)
	}
	if got := hashString(out); got != want[stage] {
		return fmt.Errorf("%w: statement %s, stage %s: digest %016x, golden %s has %016x; output:\n%s",
			ErrMismatch, name, [...]string{"parse", "sema", "plan"}[stage], got, s.gpath, want[stage], out)
	}
	return nil
}

// compute returns every corpus statement's stage digests, as the tasks verify
// them, by statement id; the golden file is this map. A fresh engine over an
// empty graph plans each statement.
func compute(corpusPath string) (map[string]digests, error) {
	stmts, err := loadCorpus(corpusPath)
	if err != nil {
		return nil, err
	}
	eng, err := newEngine()
	if err != nil {
		return nil, err
	}
	defer eng.Close() //nolint:errcheck // closes the empty in-memory paged graph; nothing to persist
	out := make(map[string]digests, len(stmts))
	for _, p := range stmts {
		var d digests
		d[stageParse] = hashString(renderParse(p.node, p.mode, p.err))
		d[stageSema] = hashString(semaOutput(p))
		d[stagePlan] = hashString(renderPlan(eng.ExplainLogical(p.q.Text, nil)))
		out[p.q.Name] = d
	}
	return out, nil
}

// semaOutput runs the Sema stage on p and renders it.
func semaOutput(p *parsed) string {
	if p.err != nil {
		return "parse error"
	}
	errs := sema.Analyse(p.node)
	return renderSema(errs, sema.MapToBolt(errs), sema.CollectParamNames(p.node))
}

// newEngine returns an engine over an empty graph on the paged engine's
// in-memory mode: the corpus is planned, never executed, so the graph's
// content does not enter the measurement (as cypher/prepare_lab_bench_test.go
// newLabEngine). Closing the engine closes the graph.
func newEngine() (*cypher.Engine, error) {
	g, err := fixture.NewStringGraph(context.Background())
	if err != nil {
		return nil, err
	}
	return cypher.NewEngine(g), nil
}

func loadCorpus(path string) ([]*parsed, error) {
	p, err := resolve(path)
	if err != nil {
		return nil, err
	}
	qs, err := feed.LoadQueryCorpus(os.DirFS(filepath.Dir(p)), filepath.Base(p))
	if err != nil {
		return nil, err
	}
	if len(qs) == 0 {
		return nil, fmt.Errorf("frontend: corpus %s is empty", p)
	}
	out := make([]*parsed, 0, len(qs))
	for _, q := range qs {
		node, mode, err := parser.ParseStatement(q.Text)
		out = append(out, &parsed{q: q, node: node, mode: mode, err: err})
	}
	return out, nil
}

// readGolden parses a golden file: lines "<id> <parse> <sema> <plan>" with
// hexadecimal digests; '#' starts a comment.
func readGolden(path string) (map[string]digests, string, error) {
	p, err := resolve(path)
	if err != nil {
		return nil, "", err
	}
	f, err := os.Open(p) //nolint:gosec // G304: the golden file a script names
	if err != nil {
		return nil, p, fmt.Errorf("frontend: golden: %w", err)
	}
	defer f.Close() //nolint:errcheck // read-only file
	out := make(map[string]digests)
	sc := bufio.NewScanner(f)
	for line := 1; sc.Scan(); line++ {
		text := strings.TrimSpace(sc.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		fs := strings.Fields(text)
		if len(fs) != 1+nStages {
			return nil, p, fmt.Errorf("frontend: %s:%d: want <id> <parse> <sema> <plan>", p, line)
		}
		var d digests
		for i := range nStages {
			if d[i], err = strconv.ParseUint(fs[1+i], 16, 64); err != nil {
				return nil, p, fmt.Errorf("frontend: %s:%d: %w", p, line, err)
			}
		}
		out[fs[0]] = d
	}
	return out, p, sc.Err()
}

// writeGolden writes ds to path in readGolden's format, sorted by id.
func writeGolden(path, header string, ds map[string]digests) error {
	p, err := resolve(path)
	if err != nil {
		return err
	}
	var b strings.Builder
	b.WriteString(header)
	for _, id := range slices.Sorted(maps.Keys(ds)) {
		d := ds[id]
		fmt.Fprintf(&b, "%s %016x %016x %016x\n", id, d[0], d[1], d[2])
	}
	return os.WriteFile(p, []byte(b.String()), 0o600)
}

// task adapts closures to perf.Task; nil setup and teardown do nothing.
type task struct {
	setup func(context.Context, *perf.RunContext) error
	// setupWorker, when non-nil, replaces setup and receives the execution's
	// Worker (perf.WorkerSetup).
	setupWorker func(context.Context, *perf.RunContext, perf.Worker) error
	do          func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error)
	// verify, when non-nil, digests the output after the clock stops
	// (perf.Verifier); nil keeps Do's digest.
	verify   func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error)
	teardown func(context.Context, *perf.RunContext, perf.Result) error
}

var (
	_ perf.WorkerSetup = (*task)(nil)
	_ perf.Verifier    = (*task)(nil)
)

func (t *task) Verify(ctx context.Context, rc *perf.RunContext, w perf.Worker, res perf.Result) (uint64, error) {
	if t.verify == nil {
		return res.Digest, nil
	}
	return t.verify(ctx, rc, w, res)
}

func (t *task) Setup(ctx context.Context, rc *perf.RunContext) error {
	return t.SetupWorker(ctx, rc, perf.Worker{Width: 1})
}

func (t *task) SetupWorker(ctx context.Context, rc *perf.RunContext, w perf.Worker) error {
	switch {
	case t.setupWorker != nil:
		return t.setupWorker(ctx, rc, w)
	case t.setup != nil:
		return t.setup(ctx, rc)
	}
	return nil
}

func (t *task) Do(ctx context.Context, rc *perf.RunContext, w perf.Worker) (perf.Result, error) {
	return t.do(ctx, rc, w)
}

func (t *task) Teardown(ctx context.Context, rc *perf.RunContext, res perf.Result) error {
	if t.teardown == nil {
		return nil
	}
	return t.teardown(ctx, rc, res)
}

// stage describes one stage task: what Do measures and what Teardown checks.
type stage struct {
	name    string
	unit    string
	pkgs    []string
	golden  int
	serial  bool                                   // perf.TaskType.Serial: never inside a parallel block
	setup   func(*corpusState)                     // unmeasured, before every execution
	measure func(*corpusState, *parsed, *stageOut) // the measured work; it stores its result in the stageOut
	render  func(*parsed, *stageOut) string        // unmeasured output rendering for verification
}

// stageOut holds what one stage execution returned, in typed fields, so the
// measured call stores its result without boxing it in an interface.
type stageOut struct {
	node  ast.Query
	mode  parser.PlanMode
	err   error
	errs  []sema.ScopeError
	bolt  *sema.SemanticError
	names []string
	plan  string
}

// Register declares the front-end task types in reg: FrontendCorpus, Parse,
// Sema, PrepareWarm and PrepareCold.
func Register(reg *perf.Registry) error {
	key := perf.NewStateKey[*corpusState]("frontend.corpus")
	plan := func(s *corpusState, p *parsed, o *stageOut) {
		o.plan, o.err = s.eng.ExplainLogical(p.q.Text, nil)
	}
	renderPlanOut := func(_ *parsed, o *stageOut) string { return renderPlan(o.plan, o.err) }
	planPkgs := []string{"cypher", "cypher/parser", "cypher/sema", "cypher/ir"}
	// A warm prepare is served from the plan cache: it runs no semantic
	// analysis (TestDeclaredPackagesAreCalled).
	warmPkgs := []string{"cypher", "cypher/parser", "cypher/ir"}
	stages := []stage{
		{name: "Parse", unit: "stmt", pkgs: []string{"cypher/parser", "cypher/parser/gen", "cypher/ast"}, golden: stageParse,
			measure: func(_ *corpusState, p *parsed, o *stageOut) {
				o.node, o.mode, o.err = parser.ParseStatement(p.q.Text)
			},
			render: func(_ *parsed, o *stageOut) string { return renderParse(o.node, o.mode, o.err) }},
		{name: "Sema", unit: "stmt", pkgs: []string{"cypher/sema"}, golden: stageSema,
			measure: func(_ *corpusState, p *parsed, o *stageOut) {
				if p.err != nil {
					return
				}
				o.errs = sema.Analyse(p.node)
				o.bolt = sema.MapToBolt(o.errs)
				o.names = sema.CollectParamNames(p.node)
			},
			render: func(p *parsed, o *stageOut) string {
				if p.err != nil {
					return "parse error"
				}
				return renderSema(o.errs, o.bolt, o.names)
			}},
		{name: "PrepareWarm", unit: "stmt", pkgs: warmPkgs, golden: stagePlan, measure: plan, render: renderPlanOut,
			setup: (*corpusState).prime},
		{name: "PrepareCold", unit: "stmt", pkgs: planPkgs, golden: stagePlan, measure: plan, render: renderPlanOut, serial: true,
			setup: func(s *corpusState) {
				s.primed.Store(false)
				s.eng.ClearPlanCache()
			}},
	}
	errs := make([]error, 0, 1+len(stages))
	errs = append(errs, reg.Register(&perf.TaskType{
		Name: "FrontendCorpus", Unit: "stmt", Packages: []string{"bench/perf/feed", "cypher/parser"},
		Params: []perf.ParamSpec{
			{Name: "corpus", Kind: perf.KindString, Default: DefaultCorpus, Doc: "statement corpus (relative to the module root)"},
			{Name: "golden", Kind: perf.KindString, Default: DefaultGolden, Doc: "golden stage digests"},
			{Name: "width", Kind: perf.KindInt, Default: "0", Doc: "width of the drawing block; 0: ${workers}"},
		},
		New: func(p perf.Params) (perf.Task, error) {
			corpus, err1 := p.Str("corpus")
			gpath, err2 := p.Str("golden")
			width, err3 := p.Int("width")
			if err := errors.Join(err1, err2, err3); err != nil {
				return nil, err
			}
			if width < 0 {
				return nil, fmt.Errorf("%w: FrontendCorpus width %d", perf.ErrInvalidValue, width)
			}
			from := corpusSource{corpus: corpus, golden: gpath}
			return &task{do: func(_ context.Context, rc *perf.RunContext, _ perf.Worker) (perf.Result, error) {
				// The same files again only bind the width again; other ones replace the state.
				s, ok := key.Get(rc)
				if !ok || s.from != from {
					next, err := openCorpus(from)
					if err != nil {
						return perf.Result{}, err
					}
					if ok {
						err = key.Close(rc)
					}
					if err == nil {
						err = key.Put(rc, next)
					}
					if err != nil {
						return perf.Result{}, errors.Join(err, next.Close())
					}
					if !ok {
						rc.RegisterInput(corpusInput{key: key, rc: rc})
					}
					s = next
				}
				wd := width
				if wd == 0 {
					var err error
					if wd, err = rc.PropInt(perf.PropWorkers); err != nil {
						return perf.Result{}, err
					}
				}
				if err := s.feed.Bind(int(wd)); err != nil {
					return perf.Result{}, err
				}
				return perf.Result{Count: int64(s.feed.Len())}, nil
			}}, nil
		},
	}))
	for _, st := range stages {
		errs = append(errs, reg.Register(&perf.TaskType{
			Name: st.name, Unit: st.unit, Packages: st.pkgs, Serial: st.serial,
			New: func(perf.Params) (perf.Task, error) { return newStageTask(key, &st), nil },
		}))
	}
	return errors.Join(errs...)
}

// newStageTask builds one instance of a stage task.
func newStageTask(key perf.StateKey[*corpusState], st *stage) perf.Task {
	var (
		s    *corpusState
		p    *parsed // the statement whose output Teardown checks; nil: none
		next *parsed
		out  stageOut
	)
	return &task{
		// setupWorker draws the execution's statement before the clock
		// starts; Do runs the stage on it alone; verify digests the
		// statement's name after the clock stops.
		setupWorker: func(_ context.Context, rc *perf.RunContext, w perf.Worker) error {
			var ok bool
			if s, ok = key.Get(rc); !ok {
				return fmt.Errorf("frontend: %s before FrontendCorpus", st.name)
			}
			p = nil
			if st.setup != nil {
				st.setup(s)
			}
			q, err := s.feed.Next(w.Index)
			if err != nil {
				return err
			}
			next = s.byName[q.Name]
			out = stageOut{}
			return nil
		},
		do: func(context.Context, *perf.RunContext, perf.Worker) (perf.Result, error) {
			st.measure(s, next, &out)
			return perf.Result{Count: 1}, nil
		},
		verify: func(context.Context, *perf.RunContext, perf.Worker, perf.Result) (uint64, error) {
			p = next
			return hashString(p.q.Name), nil
		},
		teardown: func(context.Context, *perf.RunContext, perf.Result) error {
			if p == nil {
				return nil
			}
			name := p.q.Name
			err := s.check(name, st.golden, st.render(p, &out))
			p, out = nil, stageOut{}
			return err
		},
	}
}

// openCorpus loads, parses and binds the corpus, reads the golden file and
// creates the planning engine.
func openCorpus(from corpusSource) (*corpusState, error) {
	stmts, err := loadCorpus(from.corpus)
	if err != nil {
		return nil, err
	}
	golden, gp, err := readGolden(from.golden)
	if err != nil {
		return nil, err
	}
	eng, err := newEngine()
	if err != nil {
		return nil, err
	}
	s := &corpusState{from: from, byName: make(map[string]*parsed, len(stmts)), golden: golden, gpath: gp, eng: eng}
	qs := make([]feed.Query, 0, len(stmts))
	for _, p := range stmts {
		if _, dup := s.byName[p.q.Name]; dup {
			return nil, errors.Join(fmt.Errorf("frontend: corpus statement id %q is not unique", p.q.Name), s.Close())
		}
		s.byName[p.q.Name] = p
		qs = append(qs, p.q)
	}
	s.feed = feed.NewQueries(qs)
	return s, nil
}
