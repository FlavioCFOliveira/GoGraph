package cyphereq_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ast"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/parser"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/cyphergen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// Workload sizes.
const (
	shortSeeds   = 10 // each adds a store and eight engines
	soakSeeds    = 60
	shortPerSeed = 18 // Full statements compared per seed, scaled by the multiplier
	soakPerSeed  = 30
	randomSets   = 4 // K random toggle sets
	smallGraph   = 12
	// largeGraph nodes make the population-gated rewrites (range and prefix
	// seeks, index nested-loop joins: 64 labelled nodes) reachable; soak only.
	largeGraph    = 160
	attemptFactor = 10
	stmtTimeout   = 10 * time.Second
)

// toggle is one planner optimisation of cypher.EngineOptions; set turns it on
// or off. observable reports whether turning it on can change the physical
// plan (the soak's fired check).
type toggle struct {
	name       string
	set        func(o *cypher.EngineOptions, on bool)
	observable bool
	// deps are the toggles the optimisation acts inside: the fired probe
	// compares baseline+deps+toggle with baseline+deps.
	deps []string
	// profile marks an optimisation that changes no rendered plan, only the
	// rows an operator emits: the probe compares PROFILE row counts of reads.
	profile bool
}

var toggles = []toggle{
	{"HashJoin", func(o *cypher.EngineOptions, on bool) { o.DisableHashJoin = !on }, true, nil, false},
	{"RangeIndexSeek", func(o *cypher.EngineOptions, on bool) { o.DisableRangeIndexSeek = !on }, true, nil, false},
	{"IndexSeek", func(o *cypher.EngineOptions, on bool) { o.DisableIndexSeek = !on }, true, nil, false},
	{"RelationshipIndexSeek", func(o *cypher.EngineOptions, on bool) { o.DisableRelationshipIndexSeek = !on }, true, nil, false},
	// The prefix rewrite runs inside the range seek (cypher/api.go
	// prefixSeekEnabled: "inside the range seek").
	{"PrefixIndexSeek", func(o *cypher.EngineOptions, on bool) { o.DisablePrefixIndexSeek = !on }, true, []string{"RangeIndexSeek"}, false},
	{"BitmapIntersection", func(o *cypher.EngineOptions, on bool) { o.DisableBitmapIntersection = !on }, true, nil, false},
	{"MinLabelScan", func(o *cypher.EngineOptions, on bool) { o.DisableMinLabelScan = !on }, true, nil, false},
	{"ExpandLabelPush", func(o *cypher.EngineOptions, on bool) { o.DisableExpandLabelPush = !on }, true, nil, false},
	{"ExpandIntoSeek", func(o *cypher.EngineOptions, on bool) { o.DisableExpandIntoSeek = !on }, true, nil, false},
	{"CyclicIntersect", func(o *cypher.EngineOptions, on bool) { o.EnableCyclicIntersect = on }, true, nil, false},
	{"JoinReorder", func(o *cypher.EngineOptions, on bool) { o.DisableJoinReorder = !on }, true, nil, false},
	{"AnchorSwap", func(o *cypher.EngineOptions, on bool) { o.DisableAnchorSwap = !on }, true, nil, false},
	// The pruned expand keeps its operator and detail; it emits each
	// reachable node once instead of once per path (vle_prune_plan.go).
	{"VarLengthPruning", func(o *cypher.EngineOptions, on bool) { o.DisableVarLengthPruning = !on }, true, nil, true},
	{"ParallelScan", func(o *cypher.EngineOptions, on bool) {
		o.DisableParallelScan = !on
		if on {
			o.ParallelScanThreshold = 1
		}
	}, true, nil, false},
	// Ignored by the paged engine (EngineOptions godoc, "Paged engine").
	{"ParallelBackfill", func(o *cypher.EngineOptions, on bool) { o.DisableParallelBackfill = !on }, false, nil, false},
	// Gates runtime dispatch only; "the plan SHAPE is identical in both
	// settings" (EngineOptions godoc).
	{"AdjacencyCountRewrites", func(o *cypher.EngineOptions, on bool) { o.DisableAdjacencyCountRewrites = !on }, false, nil, false},
}

func baselineOptions() cypher.EngineOptions {
	o := cypher.EngineOptions{PlanCacheCapacity: 1, ParallelScanThreshold: math.MaxInt}
	for _, tg := range toggles {
		tg.set(&o, false)
	}
	o.ParallelScanThreshold = math.MaxInt
	return o
}

func allOnOptions() cypher.EngineOptions {
	var o cypher.EngineOptions
	for _, tg := range toggles {
		tg.set(&o, true)
	}
	o.ParallelScanThreshold = 1
	return o
}

func randomOptions(r *rand.Rand) (cypher.EngineOptions, string) {
	var o cypher.EngineOptions
	var on []string
	for _, tg := range toggles {
		b := r.IntN(2) == 0
		tg.set(&o, b)
		if b {
			on = append(on, tg.name)
		}
	}
	o.ParallelScanThreshold = testfw.Pick(r, []int{1, 0, math.MaxInt})
	o.PlanCacheCapacity = testfw.Pick(r, []int{1, 0, 4})
	return o, fmt.Sprintf("random{on=%s threshold=%d cache=%d}", strings.Join(on, ","), o.ParallelScanThreshold, o.PlanCacheCapacity)
}

// engine is one configuration under duel.
type engine struct {
	name string
	eng  *cypher.Engine
}

// mutation alters a variant's rows before the comparison (detector tests).
type mutation func(r *rand.Rand, ordered bool, rows [][]any) [][]any

type stats struct {
	reads, writes, bothFail, skipped, cacheDuels int
}

type divergence struct {
	query  string
	params map[string]any
	detail string
}

func (d *divergence) Error() string {
	return fmt.Sprintf("plans disagree on\n  %s\n  params %v\n%s", d.query, d.params, d.detail)
}

// fired counts, per toggle, the statements whose physical plan the toggle
// changed.
type fired map[string]int

func TestCypherPlanEquivalence(t *testing.T) {
	testfw.Begin(t)
	soak := testfw.Layer() >= testfw.Soak
	seeds := shortSeeds
	if soak {
		seeds = soakSeeds
	}
	var total stats
	counts := fired{}
	ran := 0
	for i := range seeds {
		t.Run(fmt.Sprintf("seed%03d", i), func(t *testing.T) {
			ran++
			env := testfw.Begin(t)
			var fc fired
			if soak {
				fc = counts
			}
			st, err := runSeed(t, env, soak && i%2 == 1, nil, fc)
			if err != nil {
				t.Fatal(err)
			}
			total.reads += st.reads
			total.writes += st.writes
			total.bothFail += st.bothFail
			total.skipped += st.skipped
			total.cacheDuels += st.cacheDuels
		})
	}
	t.Logf("compared %d reads, %d writes (%d failing everywhere), %d plan-cache duels; skipped %d", total.reads, total.writes, total.bothFail, total.cacheDuels, total.skipped)
	if !soak || ran < seeds { // a -run pattern may choose some seeds, as a REPRODUCE line does
		return
	}
	var b strings.Builder
	var never []string
	for _, tg := range toggles {
		fmt.Fprintf(&b, "\n  %-24s fired %d", tg.name, counts[tg.name])
		if !tg.observable {
			b.WriteString(" (not observable from outside package cypher)")
			continue
		}
		if counts[tg.name] == 0 {
			never = append(never, tg.name)
		}
	}
	t.Logf("toggle fired counts:%s", b.String())
	if len(never) > 0 {
		t.Fatalf("toggles never changed a plan: %v; extend the statements until they fire", never)
	}
}

// TestCypherPlanEquivalenceDetectors are the detector rows: a variant whose
// unordered rows come in another order is not flagged; one that drops a row
// is.
func TestCypherPlanEquivalenceDetectors(t *testing.T) {
	testfw.Begin(t)
	permute := func(r *rand.Rand, ordered bool, rows [][]any) [][]any {
		if ordered {
			return rows
		}
		out := slices.Clone(rows)
		r.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
		return out
	}
	for i := range 2 {
		t.Run(fmt.Sprintf("permute%d", i), func(t *testing.T) {
			env := testfw.Begin(t)
			if _, err := runSeed(t, env, false, permute, nil); err != nil {
				t.Fatalf("a permutation of unordered rows was flagged: %v", err)
			}
		})
	}
	dropRow := func(r *rand.Rand, _ bool, rows [][]any) [][]any {
		if len(rows) == 0 {
			return rows
		}
		i := r.IntN(len(rows))
		return append(slices.Clone(rows[:i]), rows[i+1:]...)
	}
	const drops = 3
	ran, caught := 0, 0
	for i := range drops {
		t.Run(fmt.Sprintf("drop%d", i), func(t *testing.T) {
			ran++
			env := testfw.Begin(t)
			_, err := runSeed(t, env, false, dropRow, nil)
			var d *divergence
			if errors.As(err, &d) {
				caught++
				return
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
	if ran == drops && caught == 0 { // one seed alone may not catch it
		t.Fatal("no seed detected a variant that drops a row")
	}
}

// seed is the state of one seed's duel.
type seed struct {
	ctx     context.Context //nolint:containedctx // the seed's context, shared by every statement of one test goroutine
	t       *testing.T
	r       *rand.Rand
	engines []engine // engines[0] is the baseline
	warm    *cypher.Engine
	cold    *cypher.Engine
	probes  map[string]*cypher.Engine // baseline+deps with one toggle on, for fired
	refs    map[string]*cypher.Engine // baseline+deps, the reference of a probe
	pre     state
	mutate  mutation
	fired   fired
	st      stats
	schema  cyphergen.Schema
}

func newEngine(t *testing.T, s *storetest.Store[string, float64], o *cypher.EngineOptions) *cypher.Engine {
	eng := cypher.NewEngineWithOptions(s.Opened().Graph(), *o)
	// The anchor swap and the join reorder decide by the statistics of the engine.
	if err := eng.RefreshStatistics(context.Background()); err != nil {
		t.Fatalf("refresh of the statistics: %v", err)
	}
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("engine close: %v", err)
		}
	})
	return eng
}

func runSeed(t *testing.T, env *testfw.Env, large bool, mutate mutation, fc fired) (stats, error) {
	ctx := context.Background()
	r := env.Rand()
	s := storetest.Open[string, float64](t, env)
	// Registered before the engines: cleanups run in reverse, so every
	// engine over the store is closed first, then the store, before the
	// storetest epilogue crashes, recovers and checks it.
	t.Cleanup(func() {
		if err := s.Close(context.Background()); err != nil {
			t.Errorf("store close: %v", err)
		}
	})
	n := smallGraph
	if large {
		n = largeGraph
	}
	info, err := load(ctx, t, r, s, n)
	if err != nil {
		return stats{}, err
	}
	sd := &seed{ctx: ctx, t: t, r: r, mutate: mutate, fired: fc, schema: info.schema}
	sd.engines = append(sd.engines, engine{"baseline", newEngine(t, s, ptr(baselineOptions()))})
	for k := range randomSets {
		o, name := randomOptions(r)
		sd.engines = append(sd.engines, engine{fmt.Sprintf("set%d %s", k, name), newEngine(t, s, &o)})
	}
	sd.engines = append(sd.engines, engine{"all-on", newEngine(t, s, ptr(allOnOptions()))})
	warmOpts, coldOpts := allOnOptions(), allOnOptions()
	warmOpts.PlanCacheCapacity, coldOpts.PlanCacheCapacity = 64, 1
	sd.warm, sd.cold = newEngine(t, s, &warmOpts), newEngine(t, s, &coldOpts)
	if fc != nil {
		sd.probes, sd.refs = map[string]*cypher.Engine{}, map[string]*cypher.Engine{}
		for _, tg := range toggles {
			if !tg.observable {
				continue
			}
			ref := baselineOptions()
			for _, dep := range tg.deps {
				toggleNamed(dep).set(&ref, true)
			}
			on := ref
			tg.set(&on, true)
			sd.refs[tg.name] = sd.engines[0].eng
			if len(tg.deps) > 0 {
				sd.refs[tg.name] = newEngine(t, s, &ref)
			}
			sd.probes[tg.name] = newEngine(t, s, &on)
		}
	}
	if sd.pre, err = dumpState(ctx, sd.engines[0].eng, nil); err != nil {
		return stats{}, fmt.Errorf("pre-state: %w", err)
	}
	for _, q := range targetedStatements(r, &info) {
		if err := sd.statement(q, nil); err != nil {
			return sd.st, err
		}
	}
	perSeed := shortPerSeed
	if testfw.Layer() >= testfw.Soak {
		perSeed = soakPerSeed
	}
	want := testfw.AtLeast(r, perSeed)
	base := sd.st.reads + sd.st.writes
	for attempt := 0; sd.st.reads+sd.st.writes-base < want; attempt++ {
		if attempt == attemptFactor*want {
			return sd.st, fmt.Errorf("compared %d of %d statements after %d attempts (%d skipped)", sd.st.reads+sd.st.writes-base, want, attempt, sd.st.skipped)
		}
		q, params := cyphergen.Gen(r, sd.schema, cyphergen.Full)
		if err := sd.statement(q, params); err != nil {
			return sd.st, err
		}
	}
	return sd.st, nil
}

// ─── loading ────────────────────────────────────────────────────────────────

// loadInfo describes a loaded graph: its schema and the targets the
// targeted statements address.
type loadInfo struct {
	schema cyphergen.Schema
	// big is the most populated label; strKey a key of it with string values
	// and a btree index; eqKey a key with a hash index; relType and relKey a
	// relationship type and key with an index; labels and types in use.
	big, strKey, eqKey, relType, relKey string
	strValues                           []string
	eqValue                             string // Cypher literal
	relValue                            string // Cypher literal
	labels, types                       []string
}

func literal(v value.PropertyValue) (string, bool) {
	switch v.Kind() {
	case value.PropString:
		s, _ := v.String()
		return cypherString(s), true
	case value.PropInt64:
		i, _ := v.Int64()
		return fmt.Sprint(i), true
	case value.PropBool:
		b, _ := v.Bool()
		return fmt.Sprint(b), true
	}
	return "", false
}

// cypherString renders s as a Cypher string literal: backslash and quote
// escaped, C0 controls, DEL and U+FFFD as \u escapes (the only escape form
// GoGraph's parser reads, cypher/parser visitor.go), everything else raw — the
// rule cyphergen's own quoting follows.
func cypherString(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for _, r := range s {
		switch {
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\'':
			b.WriteString(`\'`)
		case r < 0x20 || r == 0x7f || r == utf8.RuneError:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('\'')
	return b.String()
}

func quote(name string) string { return "`" + strings.ReplaceAll(name, "`", "``") + "`" }

// load writes a graph to the store and declares indexes and constraints
// through Cypher DDL.
func load(ctx context.Context, t *testing.T, r *rand.Rand, s *storetest.Store[string, float64], maxNodes int) (loadInfo, error) {
	data := cyphergen.DomainGraph(r, maxNodes)
	tune := func(props []paged.Property) {
		for i := range props {
			v := props[i].Value
			if x, ok := v.Int64(); ok && (x > 1_000_000 || x < -1_000_000) {
				props[i].Value = value.Int64Value(x % 1_000_000)
			}
			if f, ok := v.Float64(); ok && !math.IsNaN(f) && !math.IsInf(f, 0) && f == math.Trunc(f) {
				props[i].Value = value.Float64Value(f + 0.5)
			}
			if r.IntN(20) == 0 {
				props[i].Value = randgen.PropertyValue(r, []value.PropertyKind{value.PropTemporal, value.PropPoint}, 0)
			}
		}
	}
	for i := range data.Nodes {
		tune(data.Nodes[i].Props)
	}
	for i := range data.Rels {
		tune(data.Rels[i].Props)
	}
	g := s.Graph()
	ids := make([]uint64, len(data.Nodes))
	err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		for i, n := range data.Nodes {
			id, err := tx.CreateNode(ctx, n.Labels, n.Props)
			if err != nil {
				return err
			}
			ids[i] = id
		}
		for _, rel := range data.Rels {
			if _, err := tx.CreateRel(ctx, ids[rel.Src], ids[rel.Dst], rel.Type, float64(rel.Weight), rel.Props); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return loadInfo{}, fmt.Errorf("load: %w", err)
	}
	info := loadInfo{schema: schemaOf(data)}
	info.labels, info.types = info.schema.Labels, info.schema.RelTypes
	// The most populated label and its keys by value kind.
	pop := map[string]int{}
	for _, n := range data.Nodes {
		for _, l := range n.Labels {
			pop[l]++
		}
	}
	for l, c := range pop {
		if info.big == "" || c > pop[info.big] || (c == pop[info.big] && l < info.big) {
			info.big = l
		}
	}
	strCount, eqCount := map[string]int{}, map[string]int{}
	strVals := map[string][]string{}
	eqVals := map[string]string{}
	for _, n := range data.Nodes {
		if !slices.Contains(n.Labels, info.big) {
			continue
		}
		for _, p := range n.Props {
			if sv, ok := p.Value.String(); ok {
				strCount[p.Key]++
				strVals[p.Key] = append(strVals[p.Key], sv)
			}
			if lit, ok := literal(p.Value); ok {
				eqCount[p.Key]++
				eqVals[p.Key] = lit
			}
		}
	}
	info.strKey = argmax(strCount)
	info.strValues = strVals[info.strKey]
	slices.Sort(info.strValues)
	info.eqKey = argmax(eqCount)
	info.eqValue = eqVals[info.eqKey]
	relCount, relVals := map[[2]string]int{}, map[[2]string]string{}
	for _, rel := range data.Rels {
		for _, p := range rel.Props {
			if lit, ok := literal(p.Value); ok {
				k := [2]string{rel.Type, p.Key}
				relCount[k]++
				relVals[k] = lit
			}
		}
	}
	var bestRel [2]string
	for k, c := range relCount {
		if bestRel[0] == "" || c > relCount[bestRel] || (c == relCount[bestRel] && (k[0]+k[1]) < (bestRel[0]+bestRel[1])) {
			bestRel = k
		}
	}
	info.relType, info.relKey, info.relValue = bestRel[0], bestRel[1], relVals[bestRel]

	var ddl []string
	if info.big != "" && info.strKey != "" {
		ddl = append(ddl, fmt.Sprintf("CREATE INDEX ixs FOR (n:%s) ON (n.%s) OPTIONS {indexType: 'btree'}", quote(info.big), quote(info.strKey)))
		info.schema.Indexes = append(info.schema.Indexes, paged.IndexSpec{Name: "ixs", Token: info.big, PropKey: info.strKey, Entity: record.SchemaNodes, Kind: 2})
	}
	if info.big != "" && info.eqKey != "" && info.eqKey != info.strKey {
		ddl = append(ddl, fmt.Sprintf("CREATE INDEX ixe FOR (n:%s) ON (n.%s)", quote(info.big), quote(info.eqKey)))
		info.schema.Indexes = append(info.schema.Indexes, paged.IndexSpec{Name: "ixe", Token: info.big, PropKey: info.eqKey, Entity: record.SchemaNodes, Kind: 1})
	}
	if info.relType != "" {
		ddl = append(ddl, fmt.Sprintf("CREATE INDEX ixr FOR ()-[r:%s]-() ON (r.%s)", quote(info.relType), quote(info.relKey)))
	}
	if len(info.labels) > 1 && len(info.schema.PropKeys) > 0 {
		l, k := testfw.Pick(r, info.labels), testfw.Pick(r, info.schema.PropKeys).Name
		// A UNIQUE constraint fails on duplicate values; it is then skipped.
		ddl = append(ddl,
			fmt.Sprintf("CREATE INDEX ixo FOR (n:%s) ON (n.%s)", quote(l), quote(k)),
			fmt.Sprintf("CREATE CONSTRAINT cxu FOR (n:%s) REQUIRE n.%s IS UNIQUE", quote(testfw.Pick(r, info.labels)), quote(testfw.Pick(r, info.schema.PropKeys).Name)))
	}
	setup := newEngine(t, s, ptr(cypher.EngineOptions{}))
	for _, q := range ddl {
		res, err := setup.RunInTx(ctx, q, nil)
		if err == nil {
			err = res.Close()
		}
		if err != nil && !strings.HasPrefix(q, "CREATE CONSTRAINT") {
			return loadInfo{}, fmt.Errorf("%s: %w", q, err)
		}
	}
	return info, nil
}

// ptr returns a pointer to a copy of v.
func ptr[T any](v T) *T { return &v }

func argmax(m map[string]int) string {
	best := ""
	for k, c := range m {
		if best == "" || c > m[best] || (c == m[best] && k < best) {
			best = k
		}
	}
	return best
}

// schemaOf derives the generator's Schema from loaded data.
func schemaOf(data *randgen.GraphData) cyphergen.Schema {
	labels, types := map[string]bool{}, map[string]bool{}
	kinds := map[string]map[value.PropertyKind]bool{}
	add := func(props []paged.Property) {
		for _, p := range props {
			if kinds[p.Key] == nil {
				kinds[p.Key] = map[value.PropertyKind]bool{}
			}
			kinds[p.Key][p.Value.Kind()] = true
		}
	}
	for _, n := range data.Nodes {
		for _, l := range n.Labels {
			labels[l] = true
		}
		add(n.Props)
	}
	for _, rel := range data.Rels {
		types[rel.Type] = true
		add(rel.Props)
	}
	var s cyphergen.Schema
	for l := range labels {
		s.Labels = append(s.Labels, l)
	}
	for ty := range types {
		s.RelTypes = append(s.RelTypes, ty)
	}
	slices.Sort(s.Labels)
	slices.Sort(s.RelTypes)
	keys := make([]string, 0, len(kinds))
	for k := range kinds {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		pk := cyphergen.PropKey{Name: k}
		for kind := range kinds[k] {
			pk.Kinds = append(pk.Kinds, kind)
		}
		slices.Sort(pk.Kinds)
		s.PropKeys = append(s.PropKeys, pk)
	}
	return s
}

// targetedStatements returns one statement per optimisation shape, over the
// loaded graph's own labels, keys and values, so each recogniser has an input
// it admits.
func targetedStatements(r *rand.Rand, in *loadInfo) []string {
	var out []string
	pick := func(s []string) string { return quote(testfw.Pick(r, s)) }
	if in.big != "" {
		big := quote(in.big)
		out = append(out,
			"MATCH (n) RETURN count(*) AS c, count(n) AS d",
			fmt.Sprintf("MATCH (n:%s) RETURN count(*) AS c", big))
		if in.strKey != "" && len(in.strValues) > 0 {
			k := quote(in.strKey)
			lo := in.strValues[r.IntN(len(in.strValues))]
			hi := in.strValues[min(len(in.strValues)-1, r.IntN(len(in.strValues)))]
			if hi < lo {
				lo, hi = hi, lo
			}
			lit := cypherString
			prefix := lo
			if rs := []rune(prefix); len(rs) > 2 {
				prefix = string(rs[:2])
			}
			out = append(out,
				fmt.Sprintf("MATCH (n:%s) WHERE n.%s >= %s AND n.%s <= %s RETURN n.%s AS v", big, k, lit(lo), k, lit(hi), k),
				fmt.Sprintf("MATCH (n:%s) WHERE n.%s > %s RETURN n.%s AS v", big, k, lit(hi), k),
				fmt.Sprintf("MATCH (n:%s) WHERE n.%s STARTS WITH %s RETURN n.%s AS v", big, k, lit(prefix), k))
		}
		if in.eqKey != "" && in.eqValue != "" {
			out = append(out, fmt.Sprintf("MATCH (n:%s {%s: %s}) RETURN id(n) AS i", big, quote(in.eqKey), in.eqValue),
				fmt.Sprintf("MATCH (n:%s) WHERE n.%s = %s RETURN id(n) AS i", big, quote(in.eqKey), in.eqValue))
		}
	}
	if in.relType != "" && in.relValue != "" {
		out = append(out, fmt.Sprintf("MATCH (a)-[r:%s]->(b) WHERE r.%s = %s RETURN id(a) AS a, id(b) AS b", quote(in.relType), quote(in.relKey), in.relValue))
	}
	if len(in.labels) >= 2 && len(in.types) >= 1 {
		l1, l2, ty := pick(in.labels), pick(in.labels), pick(in.types)
		out = append(out,
			fmt.Sprintf("MATCH (n:%s:%s) RETURN id(n) AS i", l1, l2),
			fmt.Sprintf("MATCH (a:%s)-[:%s]->(b:%s) RETURN id(a) AS a, id(b) AS b", l1, ty, l2),
			fmt.Sprintf("MATCH (a:%s)<-[:%s]-(b:%s) RETURN id(a) AS a, id(b) AS b", l1, ty, l2),
			// The label-push target shape (expand_dst_label_plan.go): one bare
			// destination label standing alone above the expand.
			fmt.Sprintf("MATCH (:%s)-[:%s]->(:%s) RETURN count(*) AS c", l1, ty, l2),
			fmt.Sprintf("MATCH (a:%s)-[:%s]->(b:%s) RETURN a, b", l1, ty, l2),
			fmt.Sprintf("MATCH (a:%s), (b:%s) RETURN count(*) AS c", l1, l2),
			fmt.Sprintf("MATCH (a:%s)-[:%s*1..3]->(b) RETURN DISTINCT id(b) AS b", l1, ty),
			fmt.Sprintf("MATCH (a:%s) RETURN id(a) AS a, size([(a)-[:%s]->(x) | x]) AS d", l1, ty),
			fmt.Sprintf("MATCH (a:%s) WHERE (a)-[:%s]->(:%s) RETURN id(a) AS a", l1, ty, l2))
		if len(in.schema.PropKeys) > 0 {
			k := quote(testfw.Pick(r, in.schema.PropKeys).Name)
			out = append(out, fmt.Sprintf("MATCH (a:%s), (b:%s) WHERE a.%s = b.%s RETURN id(a) AS a, id(b) AS b", l1, l2, k, k))
		}
	}
	if len(in.types) >= 1 {
		ty := pick(in.types)
		out = append(out,
			fmt.Sprintf("MATCH (a)-[:%s]->(b)-[:%s]->(c)-[:%s]->(a) RETURN id(a) AS a, id(b) AS b, id(c) AS c", ty, ty, ty),
			fmt.Sprintf("MATCH (a)-[:%s]->(b), (a)-[r:%s]->(b) RETURN id(a) AS a, id(r) AS r", ty, ty),
			fmt.Sprintf("MATCH (a)-[:%s]->(b)-[:%s]->(a) RETURN id(a) AS a, id(b) AS b", ty, ty))
	}
	return out
}

// ─── statements ─────────────────────────────────────────────────────────────

// class is what the duel may compare for a statement.
type class struct {
	ok        bool   // the statement's result is fixed by openCypher
	reason    string // why not, when !ok
	ordered   bool   // the final RETURN has an ORDER BY over named columns
	sortCols  []int  // the columns it orders by
	sortDesc  []bool
	unordered []bool // top-level collect() columns, by column index
	write     bool
}

// classify decides which parts of a statement's result openCypher fixes
// independently of the plan.
func classify(tree ast.Query) class {
	c := class{ok: true}
	branches := ast.QueryBranches(tree)
	for _, b := range branches {
		if len(b.UpdatingClauses) > 0 {
			c.write = true
		}
		if usesChosenID(b) {
			return class{reason: "the id of a created entity reaches a write: each store chooses its own"}
		}
		for _, uc := range b.UpdatingClauses {
			if why := orderSensitiveWrite(uc); why != "" {
				return class{reason: why}
			}
		}
		var projs []*ast.Projection
		for _, rc := range b.ReadingClauses {
			if w, ok := rc.(*ast.With); ok {
				projs = append(projs, w.Projection)
				for n := range ast.Walk(w) {
					if f, ok := n.(*ast.FunctionInvocation); ok && strings.EqualFold(f.Name, "collect") {
						return class{reason: "collect() in WITH: its element order reaches later clauses"}
					}
				}
			}
		}
		for _, w := range b.With {
			projs = append(projs, w.Projection)
		}
		if b.Return != nil {
			projs = append(projs, b.Return.Projection)
			for _, it := range b.Return.Projection.Items {
				if f, ok := it.Expr.(*ast.FunctionInvocation); ok && strings.EqualFold(f.Name, "collect") {
					continue
				}
				for n := range ast.Walk(it.Expr) {
					if f, ok := n.(*ast.FunctionInvocation); ok && strings.EqualFold(f.Name, "collect") {
						return class{reason: "collect() inside a RETURN expression"}
					}
				}
			}
		}
		for _, p := range projs {
			if p.Skip == nil && p.Limit == nil {
				continue
			}
			if !orderCoversItems(p) {
				return class{reason: "SKIP or LIMIT over an order that does not cover every column"}
			}
		}
	}
	if sq, ok := tree.(*ast.SingleQuery); ok && sq.Return != nil && !sq.Return.Projection.All {
		p := sq.Return.Projection
		c.unordered = make([]bool, len(p.Items))
		names := itemNames(p)
		for i, it := range p.Items {
			if f, ok := it.Expr.(*ast.FunctionInvocation); ok && strings.EqualFold(f.Name, "collect") {
				c.unordered[i] = true
			}
		}
		if len(p.OrderBy) > 0 {
			c.ordered = true
			for _, s := range p.OrderBy {
				v, ok := s.Expr.(*ast.Variable)
				idx := -1
				if ok {
					idx = slices.Index(names, v.Name)
				}
				if idx < 0 {
					c.ordered = false
					c.sortCols, c.sortDesc = nil, nil
					break
				}
				c.sortCols = append(c.sortCols, idx)
				c.sortDesc = append(c.sortDesc, s.Descending)
			}
		}
	}
	return c
}

// itemNames returns the column name of each projection item ("" when it has
// no alias and is not a variable).
func itemNames(p *ast.Projection) []string {
	out := make([]string, len(p.Items))
	for i, it := range p.Items {
		switch {
		case it.Alias != nil:
			out[i] = *it.Alias
		default:
			if v, ok := it.Expr.(*ast.Variable); ok {
				out[i] = v.Name
			}
		}
	}
	return out
}

// orderCoversItems reports whether a projection's ORDER BY names every one of
// its columns, so rows its order does not separate are equal rows.
func orderCoversItems(p *ast.Projection) bool {
	if p.All || len(p.OrderBy) == 0 {
		return false
	}
	keys := map[string]bool{}
	for _, s := range p.OrderBy {
		if v, ok := s.Expr.(*ast.Variable); ok {
			keys[v.Name] = true
		}
	}
	for _, n := range itemNames(p) {
		if n == "" || !keys[n] {
			return false
		}
	}
	return true
}

// TestClassifyChosenID pins which writes the duel compares: one that stores the
// id of an entity it creates has no fixed result (rmp #3791).
func TestClassifyChosenID(t *testing.T) {
	testfw.Begin(t)
	for q, want := range map[string]bool{
		"CREATE (n:L) SET n.p = id(n)":                    false,
		"CREATE (n:L) WITH id(n) AS i CREATE (:M {p: i})": false,
		"MERGE (n:L) ON CREATE SET n.p = id(n)":           false,
		"MATCH (n:L) SET n.p = id(n)":                     true,
		"CREATE (n:L) SET n.p = 1":                        true,
	} {
		tree, err := parser.Parse(q)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if c := classify(tree); c.ok != want {
			t.Errorf("%s: compared = %t (%s), want %t", q, c.ok, c.reason, want)
		}
	}
}

// usesChosenID reports whether b creates entities and calls id() or
// elementId() in an updating clause or a WITH. The id of a created entity is
// the store's choice, so a write that uses it may leave another state in every
// store. An id of a matched entity in the same place is set aside too.
func usesChosenID(b *ast.SingleQuery) bool {
	creates, callsID := false, false
	look := func(root ast.Node) {
		for n := range ast.Walk(root) {
			if f, ok := n.(*ast.FunctionInvocation); ok && (strings.EqualFold(f.Name, "id") || strings.EqualFold(f.Name, "elementId")) {
				callsID = true
			}
		}
	}
	for _, uc := range b.UpdatingClauses {
		switch uc.(type) {
		case *ast.Create, *ast.Merge:
			creates = true
		}
		look(uc)
	}
	for _, rc := range b.ReadingClauses {
		if w, ok := rc.(*ast.With); ok {
			look(w)
		}
	}
	for _, w := range b.With {
		look(w)
	}
	return creates && callsID
}

// orderSensitiveWrite returns why an updating clause's final state can depend
// on the order rows arrive in, or "": a SET (or MERGE ON SET) whose value
// reads a variable other than its target lets two rows write different values
// to one entity.
func orderSensitiveWrite(uc ast.UpdatingClause) string {
	var items []*ast.SetItem
	switch x := uc.(type) {
	case *ast.Set:
		items = x.Items
	case *ast.Merge:
		items = append(append(items, x.OnCreate...), x.OnMatch...)
	case *ast.Foreach:
		return "FOREACH"
	}
	for _, it := range items {
		if it.Value == nil {
			continue
		}
		target := ""
		switch tg := it.Target.(type) {
		case *ast.Variable:
			target = tg.Name
		case *ast.Property:
			if v, ok := tg.Receiver.(*ast.Variable); ok {
				target = v.Name
			}
		}
		for n := range ast.Walk(it.Value) {
			if v, ok := n.(*ast.Variable); ok && v.Name != target {
				return "SET value reads another row variable (" + v.Name + ")"
			}
		}
	}
	return ""
}

// result is one engine's outcome.
type result struct {
	cols    []string
	rows    [][]any
	err     error
	timeout bool
	st      state
}

func collect(res *cypher.Result, err error) ([]string, [][]any, error) {
	if err != nil {
		return nil, nil, err
	}
	cols := res.Columns()
	var rows [][]any
	for res.Next() {
		row := make([]any, len(cols))
		for i := range cols {
			row[i] = cyphergen.FromEngine(res.ValueAt(i))
		}
		rows = append(rows, row)
	}
	return cols, rows, errors.Join(res.Err(), res.Close())
}

func timedOut(err error) bool {
	return errors.Is(err, context.DeadlineExceeded)
}

func (sd *seed) runRead(eng *cypher.Engine, q string, params map[string]any) result {
	ctx, cancel := context.WithTimeout(sd.ctx, stmtTimeout)
	defer cancel()
	cols, rows, err := collect(eng.RunAny(ctx, q, params))
	return result{cols: cols, rows: rows, err: err, timeout: timedOut(err)}
}

func (sd *seed) runWrite(eng *cypher.Engine, q string, params map[string]any) result {
	ctx, cancel := context.WithTimeout(sd.ctx, stmtTimeout)
	defer cancel()
	tx, err := eng.BeginTx(ctx)
	if err != nil {
		return result{err: err, timeout: timedOut(err)}
	}
	cols, rows, err := collect(tx.ExecAny(q, params))
	res := result{cols: cols, rows: rows, err: err, timeout: timedOut(err)}
	if err == nil {
		res.st, res.err = dumpState(ctx, nil, tx)
		res.timeout = timedOut(res.err)
	}
	if rerr := tx.Rollback(); rerr != nil && res.err == nil {
		res.err = fmt.Errorf("rollback: %w", rerr)
	}
	return res
}

// statement duels one statement across every configuration.
func (sd *seed) statement(q string, params map[string]any) error {
	tree, err := parser.Parse(q)
	if err != nil {
		return fmt.Errorf("statement does not parse: %w\n%s", err, q)
	}
	c := classify(tree)
	if !c.ok {
		sd.st.skipped++
		return nil
	}
	results := make([]result, len(sd.engines))
	for i, e := range sd.engines {
		if c.write {
			results[i] = sd.runWrite(e.eng, q, params)
		} else {
			results[i] = sd.runRead(e.eng, q, params)
		}
		if results[i].timeout {
			sd.st.skipped++
			return nil
		}
	}
	base := results[0]
	for i := 1; i < len(results); i++ {
		if err := sd.compare(q, params, &c, &base, &results[i], sd.engines[i].name); err != nil {
			return err
		}
	}
	if base.err != nil {
		sd.st.bothFail++
	}
	if c.write {
		sd.st.writes++
	} else {
		sd.st.reads++
		if len(params) > 0 && base.err == nil {
			if err := sd.cacheDuel(q, params, &c); err != nil {
				return err
			}
		}
	}
	if sd.fired != nil {
		sd.probe(q, params, c.write)
	}
	return nil
}

func (sd *seed) diverge(q string, params map[string]any, format string, args ...any) error {
	return &divergence{query: q, params: params, detail: fmt.Sprintf(format, args...)}
}

// floatTolerance bounds the difference two accumulation orders may make to a
// float aggregate over the loaded values (magnitudes below 10^6).
func floatTolerance(f float64) float64 { return 1e-9*math.Abs(f) + 1e-6 }

// want converts the baseline's rows to the expected form: top-level floats
// within floatTolerance, collect() columns unordered, and, under a total
// ORDER BY, tie groups of rows the sort columns do not separate.
func want(c *class, base *result) cyphergen.Rows {
	w := cyphergen.Rows{Columns: base.cols, UnorderedList: c.unordered}
	for _, row := range base.rows {
		out := make([]any, len(row))
		for j, cell := range row {
			if f, ok := cell.(float64); ok {
				out[j] = cyphergen.Approx{V: f, Tol: floatTolerance(f)}
				continue
			}
			out[j] = cell
		}
		w.Data = append(w.Data, out)
	}
	if !c.ordered {
		return w
	}
	w.Ordered = true
	w.Ties = make([]int, len(base.rows))
	for i := 1; i < len(base.rows); i++ {
		w.Ties[i] = w.Ties[i-1]
		for _, col := range c.sortCols {
			if !tieEqual(base.rows[i-1][col], base.rows[i][col]) {
				w.Ties[i]++
				break
			}
		}
	}
	return w
}

// tieEqual reports whether two sort-key cells may come in either order: equal
// under equivalence, or floats within the tolerance.
func tieEqual(a, b any) bool {
	if cyphergen.EquivKey(a) == cyphergen.EquivKey(b) {
		return true
	}
	fa, oka := a.(float64)
	fb, okb := b.(float64)
	return oka && okb && math.Abs(fa-fb) <= floatTolerance(fa)+floatTolerance(fb)
}

func (sd *seed) compare(q string, params map[string]any, c *class, base, other *result, name string) error {
	switch {
	case base.err != nil && other.err != nil:
		return nil //nolint:nilerr // every configuration failing is the agreement the duel checks
	case base.err != nil:
		return sd.diverge(q, params, "%s succeeds with %d rows; the baseline fails: %v", name, len(other.rows), base.err)
	case other.err != nil:
		return sd.diverge(q, params, "%s fails: %v; the baseline returns %d rows", name, other.err, len(base.rows))
	}
	rows := other.rows
	if sd.mutate != nil {
		rows = sd.mutate(sd.r, c.ordered, rows)
	}
	if !c.write {
		if err := cyphergen.CompareRows(ptr(want(c, base)), other.cols, rows); err != nil {
			return sd.diverge(q, params, "%s against the baseline: %v", name, err)
		}
		return nil
	}
	identity, err := sameState(sd.pre, base.st, other.st)
	if err != nil {
		return sd.diverge(q, params, "%s leaves another state than the baseline: %v", name, err)
	}
	if !identity {
		// The configurations created entities in another order: identities
		// differ, so only the row count compares.
		if len(rows) != len(base.rows) || !slices.Equal(other.cols, base.cols) {
			return sd.diverge(q, params, "%s returns %d rows %q; the baseline %d rows %q", name, len(rows), other.cols, len(base.rows), base.cols)
		}
		return nil
	}
	if err := cyphergen.CompareRows(ptr(want(c, base)), other.cols, rows); err != nil {
		// Which of several identical created entities a row holds is the plan's
		// choice: compare them by content before calling it a difference.
		b, o := *base, sd.pre.anonymous(other.st, rows)
		b.rows = sd.pre.anonymous(base.st, base.rows)
		if cyphergen.CompareRows(ptr(want(c, &b)), other.cols, o) == nil {
			return nil
		}
		return sd.diverge(q, params, "%s against the baseline: %v", name, err)
	}
	return nil
}

// TestAnonymous: rows that hold identical created nodes in another order are equal,
// rows that hold another matched node, or a created node with other content, are not.
func TestAnonymous(t *testing.T) {
	testfw.Begin(t)
	pre := state{nodes: map[uint64]string{1: "A", 2: "A"}}
	post := state{nodes: map[uint64]string{1: "A", 2: "A", 7: "L", 8: "L", 9: "M"}}
	same := func(a, b uint64) bool {
		x := pre.anonymous(post, [][]any{{cyphergen.NodeRef{ID: a}, []any{cyphergen.NodeRef{ID: a}}}})
		y := pre.anonymous(post, [][]any{{cyphergen.NodeRef{ID: b}, []any{cyphergen.NodeRef{ID: b}}}})
		return cyphergen.EquivKey(x[0]) == cyphergen.EquivKey(y[0])
	}
	if !same(7, 8) || same(1, 2) || same(7, 9) || same(1, 7) {
		t.Errorf("identical created %t, matched %t, other content %t, matched and created %t; want only the first equal", same(7, 8), same(1, 2), same(7, 9), same(1, 7))
	}
}

// cacheDuel runs a read twice on the warm engine — the second time with new
// parameter values, a plan-cache hit — and compares it with the cold engine.
func (sd *seed) cacheDuel(q string, params map[string]any, c *class) error {
	first := sd.runRead(sd.warm, q, params)
	p2 := perturb(sd.r, params)
	hit := sd.runRead(sd.warm, q, p2)
	miss := sd.runRead(sd.cold, q, p2)
	if first.timeout || hit.timeout || miss.timeout {
		return nil
	}
	sd.st.cacheDuels++
	return sd.compare(q, p2, c, &miss, &hit, "plan-cache hit")
}

// perturb returns params with every value replaced by another of the same
// type.
func perturb(r *rand.Rand, params map[string]any) map[string]any {
	out := make(map[string]any, len(params))
	for k, v := range params {
		out[k] = perturbValue(r, v)
	}
	return out
}

func perturbValue(r *rand.Rand, v any) any {
	switch x := v.(type) {
	case int64:
		return int64(r.IntN(11) - 5)
	case float64:
		return math.Round(randgen.Float64(r, -100, 100)*100)/100 + 0.25
	case string:
		return randgen.String(r, randgen.ASCII, 6)
	case bool:
		return !x
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = perturbValue(r, e)
		}
		return out
	}
	return v
}

// probe counts, for each observable toggle, whether turning it on changes
// the physical plan of q against the same configuration without it
// (baseline plus the toggle's dependencies), or, for a toggle that renders no
// plan change, the PROFILE row counts of a read.
func (sd *seed) probe(q string, params map[string]any, write bool) {
	bound, err := cypher.BindParams(params)
	if err != nil {
		return
	}
	for _, tg := range toggles {
		on, ok := sd.probes[tg.name]
		if !ok {
			continue
		}
		ref := sd.refs[tg.name]
		refPlan, err1 := ref.ExplainCtx(sd.ctx, q, bound)
		onPlan, err2 := on.ExplainCtx(sd.ctx, q, bound)
		if err1 != nil || err2 != nil {
			continue
		}
		if onPlan != refPlan {
			sd.fired[tg.name]++
			continue
		}
		if tg.profile && !write {
			a, okA := sd.profileRows(ref, q, params)
			b, okB := sd.profileRows(on, q, params)
			if okA && okB && a != b {
				sd.fired[tg.name]++
			}
		}
	}
}

// profileRows runs q under PROFILE and renders every operator's name and
// measured row count, false when the statement fails.
func (sd *seed) profileRows(eng *cypher.Engine, q string, params map[string]any) (string, bool) {
	ctx, cancel := context.WithTimeout(sd.ctx, stmtTimeout)
	defer cancel()
	res, err := eng.RunAny(ctx, "PROFILE "+q, params)
	if err != nil {
		return "", false
	}
	for res.Next() {
	}
	plan := res.Profile()
	if res.Err() != nil || res.Close() != nil || plan == nil {
		return "", false
	}
	var b strings.Builder
	var walk func(n *exec.PlanNode, depth int)
	walk = func(n *exec.PlanNode, depth int) {
		fmt.Fprintf(&b, "%d %s %d\n", depth, n.Name, n.Rows)
		for i := range n.Children {
			walk(&n.Children[i], depth+1)
		}
	}
	walk(plan, 0)
	return b.String(), true
}

// toggleNamed returns the toggle called name.
func toggleNamed(name string) toggle {
	for _, tg := range toggles {
		if tg.name == name {
			return tg
		}
	}
	panic("cyphereq: no toggle " + name)
}

// ─── state ──────────────────────────────────────────────────────────────────

// state is a graph read through Cypher: node signatures and relationships by
// identity.
type state struct {
	nodes map[uint64]string
	rels  map[uint64]relState
}

type relState struct {
	src, dst uint64
	sig      string
}

// anonymous returns rows with every entity of post that pre does not have replaced
// by its content.
func (pre state) anonymous(post state, rows [][]any) [][]any {
	node := func(id uint64) any {
		if _, old := pre.nodes[id]; old {
			return cyphergen.NodeRef{ID: id}
		}
		return "created " + post.nodes[id]
	}
	rel := func(id uint64) any {
		if _, old := pre.rels[id]; old {
			return cyphergen.RelRef{ID: id}
		}
		return "created " + post.rels[id].sig
	}
	var walk func(v any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case cyphergen.NodeRef:
			return node(x.ID)
		case cyphergen.RelRef:
			return rel(x.ID)
		case []any:
			out := make([]any, len(x))
			for i, e := range x {
				out[i] = walk(e)
			}
			return out
		case map[string]any:
			out := make(map[string]any, len(x))
			for k, e := range x {
				out[k] = walk(e)
			}
			return out
		}
		return v
	}
	out := make([][]any, len(rows))
	for i, row := range rows {
		out[i], _ = walk(row).([]any)
	}
	return out
}

const (
	dumpNodes = "MATCH (n) RETURN id(n) AS id, labels(n) AS l, properties(n) AS p"
	dumpRels  = "MATCH (a)-[r]->(b) RETURN id(r) AS id, type(r) AS t, id(a) AS s, id(b) AS d, properties(r) AS p"
)

// dumpState reads the graph through eng, or through tx when it is set.
func dumpState(ctx context.Context, eng *cypher.Engine, tx *cypher.ExplicitTx) (state, error) {
	run := func(q string) ([][]any, error) {
		var res *cypher.Result
		var err error
		if tx != nil {
			res, err = tx.ExecAny(q, nil)
		} else {
			res, err = eng.RunAny(ctx, q, nil)
		}
		_, rows, err := collect(res, err)
		return rows, err
	}
	st := state{nodes: map[uint64]string{}, rels: map[uint64]relState{}}
	rows, err := run(dumpNodes)
	if err != nil {
		return st, err
	}
	for _, row := range rows {
		id, _ := row[0].(int64)
		labels, _ := row[1].([]any)
		ls := make([]string, 0, len(labels))
		for _, l := range labels {
			ls = append(ls, fmt.Sprint(l))
		}
		slices.Sort(ls)
		st.nodes[uint64(id)] = strings.Join(ls, ":") + cyphergen.Render(row[2])
	}
	rows, err = run(dumpRels)
	if err != nil {
		return st, err
	}
	for _, row := range rows {
		id, _ := row[0].(int64)
		s, _ := row[2].(int64)
		d, _ := row[3].(int64)
		st.rels[uint64(id)] = relState{src: uint64(s), dst: uint64(d), sig: fmt.Sprint(row[1]) + cyphergen.Render(row[4])}
	}
	return st, nil
}

// sameState compares two post-statement states: entities of the pre-state by
// identity, created ones matched by structure. identity reports that the
// created entities carry the same identities on both sides.
func sameState(pre, a, b state) (identity bool, err error) {
	created := func(s state) ([]cyphergen.CreatedNode, []cyphergen.CreatedRel) {
		var ns []cyphergen.CreatedNode
		for id, sig := range s.nodes {
			if _, old := pre.nodes[id]; !old {
				ns = append(ns, cyphergen.CreatedNode{ID: id, Sig: sig})
			}
		}
		var rs []cyphergen.CreatedRel
		for id, rel := range s.rels {
			if _, old := pre.rels[id]; !old {
				rs = append(rs, cyphergen.CreatedRel{ID: id, Src: rel.src, Dst: rel.dst, Sig: rel.sig})
			}
		}
		slices.SortFunc(ns, func(x, y cyphergen.CreatedNode) int { return cmp.Compare(x.ID, y.ID) })
		slices.SortFunc(rs, func(x, y cyphergen.CreatedRel) int { return cmp.Compare(x.ID, y.ID) })
		return ns, rs
	}
	for id := range pre.nodes {
		x, xok := a.nodes[id]
		y, yok := b.nodes[id]
		if xok != yok || x != y {
			return false, fmt.Errorf("node %d: baseline %q (live %v), other %q (live %v)", id, x, xok, y, yok)
		}
	}
	for id := range pre.rels {
		x, xok := a.rels[id]
		y, yok := b.rels[id]
		if xok != yok || x != y {
			return false, fmt.Errorf("relationship %d: baseline %+v (live %v), other %+v (live %v)", id, x, xok, y, yok)
		}
	}
	an, ar := created(a)
	bn, br := created(b)
	nm, rm, ok := cyphergen.MatchCreated(an, bn, ar, br)
	if !ok {
		return false, fmt.Errorf("created entities differ:\n  baseline nodes %v rels %v\n  other nodes %v rels %v", an, ar, bn, br)
	}
	identity = true
	for k, v := range nm {
		identity = identity && k == v
	}
	for k, v := range rm {
		identity = identity && k == v
	}
	return identity, nil
}
