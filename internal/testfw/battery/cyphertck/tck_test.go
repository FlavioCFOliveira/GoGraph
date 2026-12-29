package cyphertck_test

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

const (
	shortDeclarations = 60               // of the scenarios, in the short layer
	statementTimeout  = 30 * time.Second // for one statement
	cacheBytes        = 4 << 20          // the graphs hold a few records
)

func storeOptions() (store.Options[string, float64], *paged.Options) {
	return store.Options[string, float64]{Codec: txn.NewStringCodec()}, &paged.Options{NoSync: true, PageCacheBytes: cacheBytes}
}

// newTemplate creates an empty store, which every scenario opens a copy of: a copy costs
// less than a creation.
func newTemplate(t *testing.T, env *testfw.Env) string {
	t.Helper()
	dir := filepath.Join(env.TempDir(), "template")
	so, po := storeOptions()
	o, err := store.OpenPaged(dir, so, po)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.CloseCtx(context.Background()); err != nil {
		t.Fatal(err)
	}
	return dir
}

// world is one graph with the scenario's data and an engine over it.
type world struct {
	eng   *cypher.Engine
	close func() error
}

func openWorld(template, dir string, eo cypher.EngineOptions) (*world, error) { //nolint:gocritic // hugeParam: one copy a store
	if err := os.CopyFS(dir, os.DirFS(template)); err != nil {
		return nil, err
	}
	so, po := storeOptions()
	o, err := store.OpenPaged(dir, so, po)
	if err != nil {
		return nil, err
	}
	eng := cypher.NewEngineWithOptions(o.Graph(), eo)
	return &world{eng: eng, close: func() error {
		return errors.Join(eng.Close(), o.CloseCtx(context.Background()), os.RemoveAll(dir))
	}}, nil
}

// runner runs a statement: an engine, or an open transaction.
type runner func(ctx context.Context, q string, params map[string]any) (*cypher.Result, error)

// answer is a result: canonical cells.
type answer struct {
	cols []string
	rows [][]string
}

func ask(run runner, q string, params map[string]any, bags bool) (answer, error) {
	ctx, cancel := context.WithTimeout(context.Background(), statementTimeout)
	defer cancel()
	res, err := run(ctx, q, params)
	if err != nil {
		return answer{}, err
	}
	a := answer{cols: slices.Clone(res.Columns())}
	for res.Next() {
		row := make([]string, len(a.cols))
		for i := range row {
			row[i] = canon(fromEngine(res.ValueAt(i)), bags)
		}
		a.rows = append(a.rows, row)
	}
	return a, errors.Join(res.Err(), res.Close())
}

// prepare runs what comes before the last statement of s.
func prepare(run runner, s *scenario) error {
	if s.graph != "" {
		if _, err := ask(run, s.graph, nil, false); err != nil {
			return err
		}
	}
	for _, st := range s.steps[:len(s.steps)-1] {
		if _, err := ask(run, st.query, st.params, false); err != nil {
			return fmt.Errorf("%s: %w", st.query, err)
		}
	}
	return nil
}

// harness runs rewrites and counts them.
type harness struct {
	template string
	// mutate alters the rows of a variant (detector tests).
	mutate func([][]string) [][]string
}

// apply runs v on w, a graph of its own unless v only reads it, and returns the rows of
// all its statements.
func (h *harness) apply(w *world, s *scenario, v *variant, prepared bool) (a answer, err error) {
	run := runner(w.eng.RunAny)
	if v.inTx {
		tx, err := w.eng.BeginTx(context.Background())
		if err != nil {
			return a, err
		}
		run = func(_ context.Context, q string, params map[string]any) (*cypher.Result, error) {
			return tx.ExecAny(q, params)
		}
		end := tx.Rollback
		if v.commit {
			end = tx.Commit
		}
		defer func() { err = errors.Join(err, end(), h.emptyAfter(w, v)) }()
	}
	index := func() error {
		for _, ddl := range v.indexes {
			if _, err := ask(run, ddl, nil, false); err != nil {
				return fmt.Errorf("%s: %w", ddl, err)
			}
		}
		return nil
	}
	if v.early {
		if err := index(); err != nil {
			return a, err
		}
	}
	if !prepared {
		if err := prepare(run, s); err != nil {
			return a, fmt.Errorf("the statements before: %w", err)
		}
	}
	if !v.early {
		if err := index(); err != nil {
			return a, err
		}
	}
	params := s.last().params
	if v.params != nil {
		params = v.params
	}
	for _, q := range v.queries {
		part, err := ask(run, q, params, s.last().want.bagLists)
		if err != nil {
			return a, err
		}
		a.cols, a.rows = part.cols, append(a.rows, part.rows...)
	}
	if h.mutate != nil {
		a.rows = h.mutate(a.rows)
	}
	return a, nil
}

// emptyAfter: a transaction that rolls back leaves nothing.
func (h *harness) emptyAfter(w *world, v *variant) error {
	if v.commit {
		return nil
	}
	a, err := ask(w.eng.RunAny, "MATCH (n) RETURN count(n)", nil, false)
	if err == nil && a.rows[0][0] != "0" {
		return fmt.Errorf("%s nodes after the rollback", a.rows[0][0])
	}
	return err
}

// judge compares a with the table of the scenario, as v changes it; it returns what
// differs.
func judge(src *source, v *variant, a answer) string {
	want := src.s.last().want
	if len(want.cols) == 0 { // the result should be empty
		if len(a.rows) > 0 {
			return fmt.Sprintf("%d rows, want none", len(a.rows))
		}
		return ""
	}
	cols, rows := slices.Clone(a.cols), a.rows
	if v.truth {
		last := len(cols) - 1
		var kept [][]string
		for _, r := range rows {
			if r[last] == "true" {
				kept = append(kept, r[:last])
			}
		}
		cols, rows = cols[:last], kept
	}
	for i, c := range cols {
		if old, ok := v.back[c]; ok {
			cols[i] = old // a name of its own, which may need backticks in a statement
			continue
		}
		ts := lex(c)
		for j, t := range ts {
			if old, ok := v.back[t.name()]; ok && (t.kind == variable || t.kind == param) {
				ts[j].s = old
			}
		}
		cols[i] = join(ts)
	}
	if !slices.Equal(cols, want.cols) {
		// RETURN * gives its columns in the order of their names.
		if !slices.Equal(slices.Sorted(slices.Values(cols)), slices.Sorted(slices.Values(want.cols))) {
			return fmt.Sprintf("columns %q, want %q", cols, want.cols)
		}
		moved := make([][]string, len(rows))
		for i, r := range rows {
			for _, c := range want.cols {
				moved[i] = append(moved[i], r[slices.Index(cols, c)])
			}
		}
		rows = moved
	}
	groups := [][2]int{{0, len(want.rows)}} // of rows that may come in any order
	from, to := 0, len(want.rows)
	if v.sliced {
		from, to = v.from, min(v.from+v.count, len(want.rows))
	}
	ties := src.ties()
	if v.strict {
		ties = make([]int, len(want.rows))
		for i := range ties {
			ties[i] = i
		}
	}
	if want.ordered && len(v.queries) == 1 && ties != nil {
		groups = nil
		for i, g := range ties {
			if i == 0 || g != ties[i-1] {
				groups = append(groups, [2]int{i, i})
			}
			groups[len(groups)-1][1] = i + 1
		}
	}
	diff := func() string {
		return fmt.Sprintf("%d rows %s\nwant %d of %s", len(rows), show(rows), to-from, show(want.rows))
	}
	if len(rows) != to-from {
		return diff()
	}
	for _, g := range groups {
		lo, hi := max(g[0], from), min(g[1], to)
		if lo < hi && !within(want.rows[g[0]:g[1]], rows[lo-from:hi-from]) {
			return diff()
		}
	}
	return ""
}

// within reports whether the rows of got are among those of want, each as often at most.
func within(want, got [][]string) bool {
	left := map[string]int{}
	for _, r := range want {
		left[strings.Join(r, " | ")]++
	}
	for _, r := range got {
		k := strings.Join(r, " | ")
		left[k]--
		if left[k] < 0 {
			return false
		}
	}
	return true
}

func show(rows [][]string) string {
	const most = 12
	var b strings.Builder
	for i, r := range rows {
		if i == most {
			b.WriteString("\n  …")
			break
		}
		b.WriteString("\n  " + strings.Join(r, " | "))
	}
	return b.String()
}

func readOnly(q string) bool {
	return !slices.ContainsFunc(lex(q), func(t token) bool {
		return t.kind == word && slices.Contains([]string{"CREATE", "MERGE", "SET", "DELETE", "REMOVE"}, strings.ToUpper(t.s))
	})
}

// check runs every rewrite of rs on s and returns the failures by rewrite; it counts
// in applied how many scenarios each had a place in.
func (h *harness) check(t *testing.T, env *testfw.Env, s *scenario, rs []rewrite, applied map[string]int) map[string]string {
	t.Helper()
	opts, _ := engcfg.New(t, env).Engine()
	stores := 0
	open := func() *world {
		stores++
		w, err := openWorld(h.template, filepath.Join(env.TempDir(), fmt.Sprintf("store%d", stores)), opts)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	done := func(w *world) {
		if err := w.close(); err != nil {
			t.Errorf("close: %v", err)
		}
	}
	src := newSource(env.Rand(), s)
	var shared *world // the data of the scenario, for statements that only read
	if readOnly(src.q) {
		shared = open()
		defer done(shared)
		if err := prepare(shared.eng.RunAny, s); err != nil {
			t.Fatalf("%s: %v", s.id, err)
		}
	}
	failed := map[string]string{}
	for _, rw := range rs {
		v := rw.build(src)
		if v == nil {
			continue
		}
		applied[rw.name]++
		w := shared
		if shared == nil || v.inTx || len(v.indexes) > 0 {
			w = open()
		}
		a, err := h.apply(w, s, v, w == shared)
		if w != shared {
			done(w)
		}
		var why string
		if err != nil {
			why = "error: " + err.Error()
		} else {
			why = judge(src, v, a)
		}
		if why != "" {
			failed[rw.name] = fmt.Sprintf("%s\nrewrite %s\n%s\n%s\nparameters %v\n%s\nthe scenario:\n%s\n%s",
				s.id, rw.name, strings.Join(v.indexes, "\n"), strings.Join(v.queries, "\nUNION ALL\n"), v.params, why, s.before(), src.q)
		}
	}
	return failed
}

func (s *scenario) before() string {
	out := s.graph
	for _, st := range s.steps[:len(s.steps)-1] {
		out += "\n" + st.query
	}
	return strings.TrimSpace(out)
}

// picked reports whether -run names a subtest, as a REPRODUCE line does.
func picked() bool {
	f := flag.Lookup("test.run")
	return f != nil && strings.Contains(f.Value.String(), "/")
}

// TestRewrittenScenarios runs the scenarios of the openCypher TCK that expect rows under
// rewrites that keep their result, and compares with the table of the scenario. The TCK
// fixes one statement for a rule; an equivalent form can still fail. The soak layer runs
// every rewrite on every scenario it applies to, the short one on a sample.
func TestRewrittenScenarios(t *testing.T) {
	env := testfw.Begin(t)
	all := loadScenarios(t)
	excluded := map[string]int{}
	byDecl := map[string][]int{}
	var decls []string
	var chosen []int
	for i, s := range all {
		if s.excluded != "" {
			excluded[s.excluded]++
			continue
		}
		if byDecl[s.decl] == nil {
			decls = append(decls, s.decl)
		}
		byDecl[s.decl] = append(byDecl[s.decl], i)
		chosen = append(chosen, i)
	}
	eligible := len(chosen)
	full := testfw.Layer() >= testfw.Soak
	if !full && !picked() {
		// One row of an outline stands for the others: some have hundreds.
		r := env.Rand()
		r.Shuffle(len(decls), func(i, j int) { decls[i], decls[j] = decls[j], decls[i] })
		chosen = chosen[:0]
		for _, d := range decls[:min(testfw.AtLeast(r, shortDeclarations), len(decls))] {
			chosen = append(chosen, testfw.Pick(r, byDecl[d]))
		}
	}
	h := &harness{template: newTemplate(t, env)}
	applied, failures := map[string]int{}, map[string]int{}
	ran := 0
	for _, i := range chosen {
		t.Run(fmt.Sprintf("scenario%04d", i), func(t *testing.T) {
			ran++
			for name, why := range h.check(t, testfw.Begin(t), all[i], rewrites, applied) {
				failures[name]++
				t.Error(why)
			}
		})
	}
	var b strings.Builder
	for _, rw := range rewrites {
		fmt.Fprintf(&b, "\n  %-20s %5d scenarios, %d failed", rw.name, applied[rw.name], failures[rw.name])
	}
	t.Logf("%d scenarios of the TCK, %d expect rows, %d ran; left out: %v%s", len(all), eligible, ran, excluded, b.String())
	if !full || ran < eligible {
		return
	}
	for _, rw := range rewrites {
		if applied[rw.name] == 0 {
			t.Errorf("rewrite %s applies to no scenario", rw.name)
		}
	}
	if applied["identity"] != eligible {
		t.Errorf("%d of %d scenarios ran as they are", applied["identity"], eligible)
	}
}
