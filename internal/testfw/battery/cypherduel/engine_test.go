package cypherduel_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

// base is one store, with the engines that ask it.
type base struct {
	name    string
	indexed bool
	open    func(o *cypher.EngineOptions) *cypher.Engine
	adm     *cypher.Engine // without limits: it loads the graph and reads it back
	disk    *storetest.Store[string, float64]
	holds   *graph
}

// How a side runs a statement that reads. One that writes runs in an explicit transaction,
// which is rolled back, except at the side that commits.
const (
	viaRun      = "Run"
	viaStreamed = "RunStreamed"
	viaReadTx   = "BeginReadTx"
	viaCommit   = "commit"
)

// side is one way to answer a statement: a store, the options of an engine and a call.
type side struct {
	name    string
	b       *base
	opt     cypher.EngineOptions
	how     string
	limited bool // an error of a limit is an answer
	e       *cypher.Engine
}

// The property maps of the reference and of the engine hold the same parameter.
var parameters = map[string]expr.Value{"p": expr.IntegerValue(2)}

const constraint = "CREATE CONSTRAINT duel_u FOR (n:" + uniqueLabel + ") REQUIRE n." + uniqueKey + " IS UNIQUE"

var indexes = []string{
	"CREATE INDEX duel_v FOR (n:A) ON (n.v)", "CREATE INDEX duel_w FOR (n:B) ON (n.w)", "CREATE INDEX duel_s FOR (n:C) ON (n.s) OPTIONS {indexType: 'btree'}",
	"CREATE INDEX duel_b FOR (n:C) ON (n.v) OPTIONS {indexType: 'bsi'}", "CREATE INDEX duel_d FOR (n:B) ON (n.d)", "CREATE INDEX duel_r FOR ()-[r:R]-() ON (r.v)",
}

func newSides(t *testing.T, env *testfw.Env, bulk bool) (bases []*base, sides []*side) {
	t.Helper()
	disk := storetest.Open[string, float64](t, env, storetest.WithBackend(storetest.BackendSim))
	t.Cleanup(func() {
		if err := disk.Close(context.Background()); err != nil {
			t.Errorf("close of the store: %v", err)
		}
	})
	memory := func(name string, indexed bool) *base {
		g := lpgtest.StringFloat64(t)
		return &base{name: name, indexed: indexed, open: func(o *cypher.EngineOptions) *cypher.Engine { return cypher.NewEngineWithOptions(g, *o) }}
	}
	plain, indexed := memory("memory", false), memory("memory with indexes", true)
	stored := &base{name: "persistent store", indexed: true, disk: disk, open: func(o *cypher.EngineOptions) *cypher.Engine {
		return cypher.NewEngineWithOptions(disk.Opened().Graph(), *o)
	}}
	serial := cypher.EngineOptions{
		ParallelScanThreshold: math.MaxInt, DisableParallelScan: true, DisableHashJoin: true, DisableJoinReorder: true, DisableAnchorSwap: true,
		DisableVarLengthPruning: true, DisableAdjacencyCountRewrites: true, DisableExpandIntoSeek: true, DisableExpandLabelPush: true, DisableMinLabelScan: true,
		DisableIndexSeek: true, DisableRangeIndexSeek: true, DisableRelationshipIndexSeek: true,
	}
	limits := cypher.EngineOptions{ParallelScanThreshold: 1, MaxResultRows: 12, MaxResultBytes: 60_000, MaxStatementMemory: 256 << 20}
	drawn, _ := engcfg.New(t, env).Engine()
	sides = []*side{
		{name: "serial, no rewrites", b: plain, opt: serial, how: viaRun},
		{name: "default", b: plain, how: viaStreamed},
		{name: "parallel, small limits", b: plain, opt: limits, how: viaRun, limited: true},
		{name: "parallel, indexes", b: indexed, opt: cypher.EngineOptions{ParallelScanThreshold: 1}, how: viaReadTx},
		{name: "parallel, small limits, streamed", b: indexed, opt: limits, how: viaStreamed, limited: true},
		{name: "drawn options", b: indexed, opt: drawn, how: viaRun},
		{name: "persistent store", b: stored, opt: cypher.EngineOptions{ParallelScanThreshold: 1}, how: viaReadTx},
		{name: "persistent store, committed", b: stored, how: viaCommit},
	}
	if bulk {
		// Long strings against small limits of the memory: a batch of rows ends early, and a
		// parallel scan waits for its consumer or goes on without its workers.
		tight := func(limit int64, threshold int) cypher.EngineOptions {
			return cypher.EngineOptions{MaxStatementMemory: limit, ParallelScanThreshold: threshold, DisableParallelScan: threshold == 0}
		}
		sides = []*side{
			{name: "serial, no rewrites", b: plain, opt: serial, how: viaRun},
			{name: "parallel", b: plain, opt: cypher.EngineOptions{ParallelScanThreshold: 1}, how: viaStreamed},
			{name: "parallel, 2 MiB", b: plain, opt: tight(2<<20, 1), how: viaStreamed, limited: true},
			{name: "parallel, 8 MiB", b: plain, opt: tight(8<<20, 1), how: viaRun, limited: true},
			{name: "serial, 8 MiB", b: plain, opt: tight(8<<20, 0), how: viaRun, limited: true},
			{name: "parallel, pool of 16 MiB", b: indexed, opt: cypher.EngineOptions{MemoryBudget: 16 << 20, ParallelScanThreshold: 1}, how: viaReadTx, limited: true},
			{name: "persistent store, parallel, 4 MiB", b: stored, opt: tight(4<<20, 1), how: viaRun, limited: true},
			{name: "parallel, 24 MiB, committed", b: indexed, opt: tight(24<<20, 1), how: viaCommit, limited: true},
		}
	}
	bases = []*base{plain, indexed, stored}
	for _, b := range bases {
		b.adm = b.open(&cypher.EngineOptions{})
		ddl := []string{constraint}
		if b.indexed {
			ddl = append(ddl, indexes...)
		}
		for _, q := range ddl {
			if _, err := texts(b.adm.RunInTx(context.Background(), q, nil)); err != nil {
				t.Fatalf("%s: %s: %v", b.name, q, err)
			}
		}
	}
	for _, s := range sides {
		s.e = s.b.open(&s.opt)
	}
	return bases, sides
}

// texts drains r into rows of canonical values; unordered marks the columns that hold a
// list without a defined order.
func texts(r *cypher.Result, err error, unordered ...bool) ([]string, error) {
	if err != nil {
		return nil, err
	}
	var rows []string
	n := len(r.Columns())
	for r.Next() {
		cells := make([]string, n)
		for i := range cells {
			cells[i] = canonOf(r.ValueAt(i), i < len(unordered) && unordered[i])
		}
		rows = append(rows, strings.Join(cells, " | "))
	}
	return rows, errors.Join(r.Err(), r.Close())
}

type caller func(q string) (*cypher.Result, error)

// stateOf reads the whole graph, as [graph.state] gives it.
func stateOf(call caller) (string, error) {
	r, err := call("MATCH (n) RETURN n")
	out, err := texts(r, err)
	if err != nil {
		return "", err
	}
	r, err = call("MATCH (a)-[r]->(b) RETURN a, r, b")
	rels, err := texts(r, err)
	if err != nil {
		return "", err
	}
	for _, s := range rels {
		out = append(out, strings.ReplaceAll(s, " | ", ""))
	}
	slices.Sort(out)
	return strings.Join(out, "\n"), nil
}

func (b *base) call(q string) (*cypher.Result, error) {
	return b.adm.RunInTx(context.Background(), q, nil)
}

// load makes b hold g, and nothing else.
func (b *base) load(g *graph) error {
	b.holds = nil
	do := func(q string, params map[string]any) error {
		if _, err := texts(b.adm.RunInTxAny(context.Background(), q, params)); err != nil {
			return fmt.Errorf("%s: load: %s: %w", b.name, q, err)
		}
		return nil
	}
	if err := do("MATCH (n) DETACH DELETE n", nil); err != nil {
		return err
	}
	// param gives the properties; a date travels as text.
	param := func(props map[string]any, more map[string]any) map[string]any {
		p := maps.Clone(props)
		if d, ok := p["d"].(date); ok {
			delete(p, "d")
			more["d"] = dateText(d)
		} else {
			more["d"] = nil
		}
		more["p"] = p
		return more
	}
	nodes := map[string][]any{}
	at := map[*node]int{}
	for _, n := range g.ns {
		l := ""
		for _, name := range slices.Sorted(maps.Keys(n.labels)) {
			l += ":" + name
		}
		nodes[l] = append(nodes[l], param(n.props, map[string]any{}))
	}
	for _, l := range slices.Sorted(maps.Keys(nodes)) {
		if err := do("UNWIND $l AS m CREATE (x"+l+") SET x = m.p, x.d = date(m.d)", map[string]any{"l": nodes[l]}); err != nil {
			return err
		}
	}
	// The ends of the relationships, in the order of i, are found by their place in a list.
	var ends []any
	rels := map[string][]any{}
	for _, n := range g.ns { // in the order of i
		for _, r := range g.rs {
			if _, seen := at[n]; !seen && (r.a == n || r.b == n) {
				at[n] = len(ends)
				ends = append(ends, n.props["i"])
			}
		}
	}
	for _, r := range g.rs {
		rels[r.typ] = append(rels[r.typ], param(r.props, map[string]any{"a": int64(at[r.a]), "b": int64(at[r.b])}))
	}
	for _, typ := range slices.Sorted(maps.Keys(rels)) {
		q := "MATCH (x) WHERE x.i IN $ends WITH x ORDER BY x.i WITH collect(x) AS l UNWIND $l AS m WITH l[m.a] AS a, l[m.b] AS b, m CREATE (a)-[r:" + typ + "]->(b) SET r = m.p, r.d = date(m.d)"
		if err := do(q, map[string]any{"ends": ends, "l": rels[typ]}); err != nil {
			return err
		}
	}
	b.holds = g
	if g.wide {
		got, err := texts(b.call("MATCH (n) OPTIONAL MATCH (n)-[r]->() RETURN count(DISTINCT n), count(r)"))
		if want := fmt.Sprintf("%d | %d", len(g.ns), len(g.rs)); err != nil || len(got) != 1 || got[0] != want {
			return fmt.Errorf("%s: load: %v nodes and relationships, want %s: %w", b.name, got, want, err)
		}
		return nil
	}
	return b.unchanged()
}

// unchanged returns an error when b does not hold exactly the graph it was given.
func (b *base) unchanged() error {
	got, err := stateOf(b.call)
	if err != nil {
		return err
	}
	if want := b.holds.state(); got != want {
		return fmt.Errorf("%s holds\n%s\nwant\n%s", b.name, got, want)
	}
	return nil
}

// answer is what a statement gives: rows and the graph it leaves, or the error of the
// UNIQUE constraint.
type answer struct {
	rows    []string
	state   string
	refused bool
}

func (a *answer) equal(b *answer, write bool) bool {
	if a.refused || b.refused {
		return a.refused == b.refused
	}
	return slices.Equal(a.rows, b.rows) && (!write || a.state == b.state)
}

func (a *answer) String() string {
	if a.refused {
		return "the error of the UNIQUE constraint"
	}
	s := fmt.Sprintf("%d rows %.1500q", len(a.rows), a.rows)
	if a.state != "" {
		s += fmt.Sprintf("\n  and the graph\n%.3000s", a.state)
	}
	return s
}

// ask runs st at s, which must hold the graph.
func (s *side) ask(st *statement) (answer, error) {
	ctx := context.Background()
	unordered := make([]bool, len(st.cols))
	for i, c := range st.cols {
		unordered[i] = c.k == kBag || c.k == kNodes
	}
	finish := func(r *cypher.Result, err error) (answer, error) {
		rows, err := texts(r, err, unordered...)
		if errors.Is(err, exec.ErrConstraintViolation) {
			return answer{refused: true}, nil
		}
		if !st.total {
			slices.Sort(rows)
		}
		return answer{rows: rows}, err
	}
	if st.write && s.how == viaCommit {
		a, err := finish(s.e.RunInTx(ctx, st.s, parameters))
		if err == nil && !a.refused {
			a.state, err = stateOf(s.b.call)
		}
		return a, err
	}
	if !st.write {
		switch s.how {
		case viaStreamed:
			return finish(s.e.RunStreamed(ctx, st.s, parameters))
		case viaReadTx:
			tx, err := s.e.BeginReadTx(ctx)
			if err != nil {
				return answer{}, err
			}
			a, err := finish(tx.Exec(st.s, parameters))
			return a, errors.Join(err, tx.Rollback())
		}
		return finish(s.e.Run(ctx, st.s, parameters))
	}
	tx, err := s.e.BeginTx(ctx)
	if err != nil {
		return answer{}, err
	}
	a, err := finish(tx.Exec(st.s, parameters))
	if err == nil && !a.refused {
		// The engine of the side may have small limits, and its transaction is the only one
		// that sees the graph: read it in parts when the limit asks for it.
		a.state, err = stateOf(func(q string) (*cypher.Result, error) { return tx.Exec(q, nil) })
	}
	return a, errors.Join(err, tx.Rollback())
}

// ofLimit reports whether err says that a limit of the engine refused a statement.
func ofLimit(err error) bool {
	return errors.Is(err, cypher.ErrResultRowsExceeded) || errors.Is(err, cypher.ErrResultBytesExceeded) || errors.Is(err, cypher.ErrStatementMemoryExceeded) ||
		errors.Is(err, cypher.ErrMemoryPoolExhausted) ||
		err != nil && strings.HasSuffix(err.Error(), "memory cap exceeded") // the state of one operator is held to the limit of the result
}

// restore brings the store of a side that committed back to its graph, now and then through
// a power failure, after which the store must hold want.
func (s *side) restore(r *rand.Rand, want string) error {
	b := s.b
	g := b.holds
	if r != nil && b.disk != nil && r.IntN(25) == 0 {
		b.disk.Crash(testfw.Pick(r, []storetest.CrashKind{storetest.CrashProcess, storetest.CrashHost, storetest.CrashHostTorn}))
		if err := b.disk.Reopen(context.Background()); err != nil {
			return fmt.Errorf("reopen after a crash: %w", err)
		}
		b.adm = b.open(&cypher.EngineOptions{})
		if got, err := stateOf(b.call); err != nil || got != want {
			return fmt.Errorf("after a crash the store holds\n%s\nwant\n%s\n%w", got, want, err)
		}
		return errReopened
	}
	return b.load(g)
}

// errReopened says that the engines of a store are to be opened again.
var errReopened = errors.New("the store was reopened")
