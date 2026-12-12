// Example 02_property_graph — build a labelled property graph (LPG) with an
// optional type schema, then run label- and property-indexed MATCH-style
// queries and read the typed properties back out.
//
// This example is the property-graph counterpart to the scale benchmark in
// example 26: it models a realistic employee directory at a configurable
// scale, drives it through the [graph/query] engine's index-backed
// predicates, and reports the evidence that matters for an LPG — build
// throughput, index-backed query latency, live heap and the store's on-disk
// bytes per node — while pinning the deterministic shape with a regression
// test.
//
// # Engine
//
// The graph lives on the paged engine's in-memory mode (paged.OpenInMemory: a
// private temporary store with no fsync, removed when the graph closes). Every
// lpg.Graph write is one storage transaction; the queries run on the
// store-backed query engine (query.NewStore), which reads one snapshot through
// the store's cursors.
//
// # Model
//
//	(:Person {id, name, age, salary, active, dept})   // id is a stable "p<NNN>" key
//	(:Person:Manager {…})                             // a fraction of persons are managers
//	(:Org    {id, name, founded, revenue})            // id is a stable "o<NNN>" key
//	(:Person)-[:WORKS_AT]->(:Org)                      // every person works at one org
//
// Each :Person carries five typed properties spanning the four scalar kinds:
// a string name, an int64 age, a float64 salary, a bool active flag, and a
// string dept (one of a fixed set of departments). A configurable fraction of
// persons additionally carry the :Manager label. Each :Org carries a string
// name, an int64 founded year, and a float64 revenue. All values are drawn
// from a seeded RNG, so fixing -seed fixes the data shape — and therefore every
// indexed match count and every read-back value — exactly.
//
// # Schema
//
// An optional [schema.Schema] is declared (the labels and the typed property
// keys) and installed as the graph's validator, so every property write is
// type-checked at the boundary: writing a value whose kind disagrees with its
// declaration is rejected before it lands. The schema is the optional half of
// the LPG contract this example demonstrates; disable it with -schema=false to
// see the same data built without validation.
//
// # Queries
//
// The label token index and two property indexes (Person.dept and
// Person.active, created before the build and maintained by every write) back
// four representative point lookups, each reported as a deterministic match
// count plus a volatile latency line:
//
//	MATCH (p:Person)                            -> count of persons
//	MATCH (p:Person:Manager)                    -> count of managers (label intersection)
//	MATCH (p:Person {dept:'Engineering'})       -> count by string property
//	MATCH (p:Person {active:true})              -> count by bool property
//	MATCH (m:Manager)-->(o:Org)                 -> orgs reachable one hop from a manager
//
// For a fixed sample person the example then reads its five typed properties
// back out through [lpg.Graph.NodePropertyCtx], demonstrating typed property
// RETRIEVAL — the other half of the round trip.
//
// # Scale
//
// Run with no flags the example builds a small, deterministic default
// (2000 persons, 50 orgs) that the regression test pins and that builds in
// well under a second. Every dimension is a flag, so the same binary scales up
// to a size where the heap and latency figures become interesting:
//
//	go run ./examples/02_property_graph -persons 2000000 -orgs 5000 -seed 7
//
// The deterministic data shape is reproducible for a fixed -seed; only the
// telemetry (lines prefixed with "# ") varies between runs and machines.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/examples/internal/exprof"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/schema"
	"github.com/FlavioCFOliveira/GoGraph/graph/query"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

const (
	// pageCacheBytes is the page-cache arena of the example's paged store:
	// 64 MiB, the engine's default, which holds the default directory
	// resident.
	pageCacheBytes = 64 << 20
	// closeTimeout bounds the graph's close (final checkpoint and store
	// removal).
	closeTimeout = 30 * time.Second
	// indexKindBTree is the ordered property index kind (storage format
	// §12.3 subKind 2, cypher.IndexKind numbering).
	indexKindBTree = 2
)

// Node labels, relationship type, and property keys. Centralised so the model
// is described in exactly one place and a rename surfaces as a compile error
// everywhere it is used.
const (
	labelPerson  = "Person"
	labelManager = "Manager" // secondary label on a fraction of persons
	labelOrg     = "Org"

	relWorksAt = "WORKS_AT" // (:Person)-[:WORKS_AT]->(:Org)

	propID      = "id"      // string
	propName    = "name"    // string
	propAge     = "age"     // int64
	propSalary  = "salary"  // float64
	propActive  = "active"  // bool
	propDept    = "dept"    // string
	propFounded = "founded" // int64 (Org)
	propRevenue = "revenue" // float64 (Org)
)

// departments is the fixed set of department names a :Person may belong to.
// Index 0 ("Engineering") is the department the indexed string-property query
// counts, so its share of the population is deterministic for a fixed seed.
var departments = []string{
	"Engineering", "Sales", "Marketing", "Finance", "Support", "Operations",
}

// Fixed value ranges for the synthetic typed properties. These shape the
// *values* a node carries, not the *scale* of the dataset, so they are kept as
// constants rather than flags (the standard reserves flags for scale/shape
// dimensions). Drawing every value from these fixed ranges keeps the dataset
// reproducible for a given seed.
const (
	minAge    = 21      // minimum :Person age (inclusive)
	maxAge    = 65      // maximum :Person age (inclusive)
	minSalary = 35_000  // minimum :Person salary (inclusive)
	maxSalary = 180_000 // maximum :Person salary (exclusive)
)

// config captures every scale and shape knob of the example. The zero value is
// not valid; build one with defaultConfig and override fields from flags (see
// main) or construct one directly (see the regression test).
type config struct {
	persons    int   // number of :Person nodes
	orgs       int   // number of :Org nodes
	managerPct int   // percentage of persons that also carry the :Manager label (0..100)
	activePct  int   // percentage of persons whose active flag is true (0..100)
	seed       int64 // RNG seed; fixes the deterministic data shape
	schemaOn   bool  // install the type schema as a runtime validator
}

// defaultConfig returns the small, deterministic default the regression test
// pins: 2000 persons across 50 organisations, a fifth of them managers and
// three-quarters active. It builds in well under a second.
func defaultConfig() config {
	return config{
		persons:    2000,
		orgs:       50,
		managerPct: 20,
		activePct:  75,
		seed:       1,
		schemaOn:   true,
	}
}

// validate rejects a configuration that cannot produce the requested shape. It
// is checked once, at the boundary, before any work.
func (c config) validate() error {
	switch {
	case c.persons <= 0:
		return fmt.Errorf("persons must be > 0, got %d", c.persons)
	case c.orgs <= 0:
		return fmt.Errorf("orgs must be > 0, got %d", c.orgs)
	case c.managerPct < 0 || c.managerPct > 100:
		return fmt.Errorf("managerPct must be in [0,100], got %d", c.managerPct)
	case c.activePct < 0 || c.activePct > 100:
		return fmt.Errorf("activePct must be in [0,100], got %d", c.activePct)
	}
	return nil
}

func main() {
	cfg := defaultConfig()
	flag.IntVar(&cfg.persons, "persons", cfg.persons, "number of Person nodes")
	flag.IntVar(&cfg.orgs, "orgs", cfg.orgs, "number of Org nodes")
	flag.IntVar(&cfg.managerPct, "manager-pct", cfg.managerPct, "percentage of persons that are managers (0..100)")
	flag.IntVar(&cfg.activePct, "active-pct", cfg.activePct, "percentage of persons that are active (0..100)")
	flag.Int64Var(&cfg.seed, "seed", cfg.seed, "RNG seed (fixes the deterministic data shape)")
	flag.BoolVar(&cfg.schemaOn, "schema", cfg.schemaOn, "install the type schema as a runtime validator")
	prof := exprof.Bind(flag.CommandLine)
	flag.Parse()

	if err := prof.Run(os.Stdout, func() error {
		return run(context.Background(), os.Stdout, cfg)
	}); err != nil {
		log.Fatal(err)
	}
}

// run builds the employee directory described by cfg, declares its optional
// schema, runs the index-backed query battery, reads typed properties back,
// and writes a report to w. Bare lines carry deterministic facts (counts and
// read-back values, reproducible for a fixed seed); lines prefixed with "# "
// carry volatile telemetry (durations, throughput, heap figures) that vary per
// run and per machine. All output goes to w so a test can capture and assert
// on the deterministic lines.
func run(ctx context.Context, w io.Writer, cfg config) (err error) {
	if err := cfg.validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}

	fmt.Fprintf(w, "config.persons=%d\n", cfg.persons)
	fmt.Fprintf(w, "config.orgs=%d\n", cfg.orgs)
	fmt.Fprintf(w, "config.manager_pct=%d\n", cfg.managerPct)
	fmt.Fprintf(w, "config.active_pct=%d\n", cfg.activePct)
	fmt.Fprintf(w, "config.seed=%d\n", cfg.seed)
	fmt.Fprintf(w, "config.schema=%t\n", cfg.schemaOn)

	base := readMem()

	pg, err := openGraph(ctx)
	if err != nil {
		return err
	}
	g := pg.LPG()
	defer func() { err = errors.Join(err, closeGraph(ctx, g)) }()

	// The two property indexes the queries seek through. Created on the empty
	// store, they are ONLINE at once and every write below maintains them.
	if err := createIndexes(ctx, pg); err != nil {
		return err
	}

	// Optional schema: declare the labels and the typed property keys, then
	// install it as the graph's validator so every property write is
	// type-checked at the boundary before it lands.
	if cfg.schemaOn {
		if err := installSchema(g); err != nil {
			return fmt.Errorf("schema: %w", err)
		}
	}

	stats, err := build(ctx, g, cfg)
	if err != nil {
		return fmt.Errorf("build: %w", err)
	}

	// This is a build-then-query workload: the graph is fully assembled above
	// and only read from here on.
	if err := ctx.Err(); err != nil {
		return err
	}

	fmt.Fprintf(w, "nodes.persons=%d\n", stats.persons)
	fmt.Fprintf(w, "nodes.orgs=%d\n", stats.orgs)
	fmt.Fprintf(w, "edges.works_at=%d\n", stats.worksAt)

	built := readMem()
	totalNodes := stats.persons + stats.orgs
	fmt.Fprintf(w, "# build.elapsed=%s\n", stats.elapsed.Round(time.Microsecond))
	fmt.Fprintf(w, "# build.node_rate=%.0f nodes/s\n", rate(totalNodes, stats.elapsed))
	fmt.Fprintf(w, "# mem.heap_alloc=%s\n", humanBytes(built.HeapAlloc))
	fmt.Fprintf(w, "# mem.heap_growth=%s\n", humanBytes(built.HeapAlloc-base.HeapAlloc))
	fmt.Fprintf(w, "# mem.total_alloc=%s\n", humanBytes(built.TotalAlloc-base.TotalAlloc))
	fmt.Fprintf(w, "# mem.num_gc=%d\n", built.NumGC-base.NumGC)
	// The graph's records live in the store's data files (cached in the
	// off-heap page-cache arena), not on the Go heap, so its footprint is the
	// store directory's size.
	disk, err := dirBytes(pg.Components().Dir)
	if err != nil {
		return fmt.Errorf("store size: %w", err)
	}
	fmt.Fprintf(w, "# store.disk_bytes=%s\n", humanBytes(disk))
	fmt.Fprintf(w, "# store.disk_bytes_per_node=%.1f\n", safeDiv(float64(disk), float64(totalNodes)))

	// Run the index-backed query battery on the store-backed query engine.
	eng := query.NewStore(pg)
	if err := runQueries(ctx, eng, w); err != nil {
		return fmt.Errorf("queries: %w", err)
	}

	// Typed property read-back for a fixed sample person.
	if err := readBack(ctx, g, stats.samplePerson, w); err != nil {
		return fmt.Errorf("read-back: %w", err)
	}
	return nil
}

// openGraph opens the example's graph on the paged engine's in-memory mode:
// a private temporary store with no fsync, removed when the graph closes.
func openGraph(ctx context.Context) (*paged.Graph[string, int64], error) {
	pg, err := paged.OpenInMemory(ctx, paged.Config[string, int64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewInt64WeightCodec(),
	}, &paged.Options{PageCacheBytes: pageCacheBytes})
	if err != nil {
		return nil, fmt.Errorf("open paged graph: %w", err)
	}
	return pg, nil
}

// closeGraph closes g, which closes its paged store and removes its
// directory, bounded by closeTimeout.
func closeGraph(ctx context.Context, g *lpg.Graph[string, int64]) error {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
	defer cancel()
	return g.CloseCtx(cctx)
}

// createIndexes creates the ordered property indexes on Person.dept and
// Person.active that the two property lookups seek through.
func createIndexes(ctx context.Context, pg *paged.Graph[string, int64]) error {
	for _, key := range []string{propDept, propActive} {
		if _, err := pg.CreateIndex(ctx, paged.IndexSpec{
			Name:    "person_" + key,
			Token:   labelPerson,
			PropKey: key,
			Entity:  record.SchemaNodes,
			Kind:    indexKindBTree,
		}); err != nil {
			return fmt.Errorf("create index on :%s(%s): %w", labelPerson, key, err)
		}
	}
	return nil
}

// dirBytes returns the total size of the regular files under dir.
func dirBytes(dir string) (uint64, error) {
	var total uint64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		total += uint64(info.Size()) //nolint:gosec // G115: a regular file's size is never negative.
		return nil
	})
	return total, err
}

// installSchema declares the labels and the typed property keys of the model
// and installs the schema as the graph's runtime validator, so every property
// write is type-checked before it is applied. The schema keeps its own label
// and property-key registries: it validates by name, and the paged store
// keeps its own token ids.
func installSchema(g *lpg.Graph[string, int64]) error {
	s := schema.New(lpg.NewLabelRegistry(), lpg.NewPropertyKeyRegistry())
	for _, l := range []string{labelPerson, labelManager, labelOrg} {
		if _, err := s.RegisterLabel(l); err != nil {
			return fmt.Errorf("register label %q: %w", l, err)
		}
	}

	decls := []struct {
		key  string
		kind lpg.PropertyKind
	}{
		{propID, lpg.PropString},
		{propName, lpg.PropString},
		{propAge, lpg.PropInt64},
		{propSalary, lpg.PropFloat64},
		{propActive, lpg.PropBool},
		{propDept, lpg.PropString},
		{propFounded, lpg.PropInt64},
		{propRevenue, lpg.PropFloat64},
	}
	for _, d := range decls {
		if _, err := s.RegisterProperty(d.key, d.kind); err != nil {
			return fmt.Errorf("RegisterProperty %s: %w", d.key, err)
		}
	}
	g.SetValidator(s)
	return nil
}

// buildStats reports the realised shape of a build plus its wall-clock cost and
// a sample person to anchor the property read-back.
type buildStats struct {
	samplePerson string // key of a fixed person for the read-back
	persons      int
	orgs         int
	worksAt      int
	elapsed      time.Duration
}

// build materialises the directory described by cfg into g. It first creates
// the orgs (so WORKS_AT targets exist before the edges reference them), then
// the persons with their typed properties and labels, wiring each to a randomly
// chosen org. Keys are stable ("o<NNN>" / "p<NNN>") so the shape — and the
// sample person — is reproducible for a fixed seed. The build honours ctx
// cancellation on a periodic check.
func build(ctx context.Context, g *lpg.Graph[string, int64], cfg config) (buildStats, error) {
	//nolint:gosec // G404: a seeded math/rand is intentional here — the example
	// must reproduce a fixed dataset for a given -seed; crypto/rand would defeat that.
	rng := rand.New(rand.NewSource(cfg.seed))
	start := time.Now()

	orgIDs := make([]string, cfg.orgs)
	for i := 0; i < cfg.orgs; i++ {
		id := fmt.Sprintf("o%d", i)
		orgIDs[i] = id
		if err := g.SetNodeLabel(id, labelOrg); err != nil {
			return buildStats{}, fmt.Errorf("SetNodeLabel Org on %s: %w", id, err)
		}
		props := map[string]lpg.PropertyValue{
			propID:      lpg.StringValue(id),
			propName:    lpg.StringValue(orgName(rng)),
			propFounded: lpg.Int64Value(int64(1950 + rng.Intn(75))),
			propRevenue: lpg.Float64Value(roundCents(1_000_000 + rng.Float64()*5_000_000_000)),
		}
		if err := setProps(g, id, props); err != nil {
			return buildStats{}, err
		}
	}

	worksAt := 0
	const ageSpan = maxAge - minAge + 1
	for i := 0; i < cfg.persons; i++ {
		if i%checkEvery == 0 {
			if err := ctx.Err(); err != nil {
				return buildStats{}, err
			}
		}
		id := fmt.Sprintf("p%d", i)
		if err := g.SetNodeLabel(id, labelPerson); err != nil {
			return buildStats{}, fmt.Errorf("SetNodeLabel Person on %s: %w", id, err)
		}
		// A fraction of persons additionally carry the :Manager label.
		if rng.Intn(100) < cfg.managerPct {
			if err := g.SetNodeLabel(id, labelManager); err != nil {
				return buildStats{}, fmt.Errorf("SetNodeLabel Manager on %s: %w", id, err)
			}
		}
		props := map[string]lpg.PropertyValue{
			propID:     lpg.StringValue(id),
			propName:   lpg.StringValue(personName(rng)),
			propAge:    lpg.Int64Value(int64(minAge + rng.Intn(ageSpan))),
			propSalary: lpg.Float64Value(roundCents(minSalary + rng.Float64()*(maxSalary-minSalary))),
			propActive: lpg.BoolValue(rng.Intn(100) < cfg.activePct),
			propDept:   lpg.StringValue(departments[rng.Intn(len(departments))]),
		}
		if err := setProps(g, id, props); err != nil {
			return buildStats{}, err
		}
		// Every person works at one randomly chosen org.
		if err := g.AddEdgeLabeled(id, orgIDs[rng.Intn(cfg.orgs)], 1, relWorksAt); err != nil {
			return buildStats{}, fmt.Errorf("AddEdgeLabeled %s-[WORKS_AT]: %w", id, err)
		}
		worksAt++
	}

	return buildStats{
		persons:      cfg.persons,
		orgs:         cfg.orgs,
		worksAt:      worksAt,
		samplePerson: "p0",
		elapsed:      time.Since(start),
	}, nil
}

// checkEvery bounds how often the build polls ctx for cancellation: often
// enough that a cancelled large build stops promptly, rare enough that the
// check is free relative to the surrounding work.
const checkEvery = 4096

// setProps writes a node's typed properties. When a schema validator is
// installed each write is type-checked before it lands, so a kind mismatch
// surfaces here as an error.
func setProps(g *lpg.Graph[string, int64], id string, props map[string]lpg.PropertyValue) error {
	for k, v := range props {
		if err := g.SetNodeProperty(id, k, v); err != nil {
			return fmt.Errorf("SetNodeProperty %s on %s: %w", k, id, err)
		}
	}
	return nil
}

// roundCents rounds a monetary amount to two decimal places so the float64
// values are clean and reproducible across platforms.
func roundCents(v float64) float64 {
	return float64(int64(v*100+0.5)) / 100
}

// ─────────────────────────────────────────────────────────────────────────────
// Query battery
// ─────────────────────────────────────────────────────────────────────────────

// runQueries executes the index-backed point lookups against eng, printing one
// deterministic count line and one volatile latency line ("# ...") per query.
// Label seeds come from the store's label token index and the two property
// lookups seek the Person.dept and Person.active indexes; every match is
// rechecked against the snapshot, so the counts never depend on an index.
func runQueries(ctx context.Context, eng *query.StoreEngine[string, int64], w io.Writer) error {
	person := query.WithLabel[string, int64](labelPerson)
	manager := query.WithLabel[string, int64](labelManager)
	queries := []struct {
		name string
		run  func(p *query.StorePattern[string, int64]) *query.StorePattern[string, int64]
	}{
		// Label scan: count of persons.
		{"persons", func(p *query.StorePattern[string, int64]) *query.StorePattern[string, int64] {
			return p.Vertex(ctx, person)
		}},
		// Label intersection: persons that are also managers.
		{"managers", func(p *query.StorePattern[string, int64]) *query.StorePattern[string, int64] {
			return p.Vertex(ctx, person, manager)
		}},
		// Indexed lookup by string property: persons in Engineering.
		{"dept_engineering", func(p *query.StorePattern[string, int64]) *query.StorePattern[string, int64] {
			return p.Vertex(ctx, person, query.WithProperty[string, int64](propDept, lpg.StringValue(departments[0])))
		}},
		// Indexed lookup by bool property: active persons.
		{"active", func(p *query.StorePattern[string, int64]) *query.StorePattern[string, int64] {
			return p.Vertex(ctx, person, query.WithProperty[string, int64](propActive, lpg.BoolValue(true)))
		}},
		// One-hop expansion from the label index: distinct orgs reachable
		// from a manager. WORKS_AT is the only Person->Org edge, so the
		// out-neighbours of the managers are exactly the orgs that employ at
		// least one manager.
		{"manager_orgs", func(p *query.StorePattern[string, int64]) *query.StorePattern[string, int64] {
			return p.Vertex(ctx, manager).Out(ctx)
		}},
	}
	for _, q := range queries {
		if err := count(ctx, eng, w, q.name, q.run); err != nil {
			return fmt.Errorf("q.%s: %w", q.name, err)
		}
	}
	return ctx.Err()
}

// count runs one indexed query at a fresh snapshot, timing it, and prints the
// deterministic match count as a fact line and the volatile latency as a "# "
// telemetry line.
func count(ctx context.Context, eng *query.StoreEngine[string, int64], w io.Writer, name string,
	build func(p *query.StorePattern[string, int64]) *query.StorePattern[string, int64],
) error {
	start := time.Now()
	p, err := eng.Match(ctx)
	if err != nil {
		return err
	}
	defer p.Close()
	n, err := build(p).Cardinality()
	if err != nil {
		return err
	}
	d := time.Since(start)
	fmt.Fprintf(w, "q.%s=%d\n", name, n)
	fmt.Fprintf(w, "# q.%s.latency=%s\n", name, d.Round(time.Nanosecond))
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Typed property read-back
// ─────────────────────────────────────────────────────────────────────────────

// readBack fetches the five typed properties of the sample person back out of
// the graph through lpg.Graph.NodePropertyCtx, demonstrating typed property
// RETRIEVAL — the read half of the round trip. Each value is printed as a
// deterministic fact line (reproducible for a fixed seed).
func readBack(ctx context.Context, g *lpg.Graph[string, int64], key string, w io.Writer) error {
	name, err := stringProp(ctx, g, key, propName)
	if err != nil {
		return err
	}
	age, err := int64Prop(ctx, g, key, propAge)
	if err != nil {
		return err
	}
	salary, err := float64Prop(ctx, g, key, propSalary)
	if err != nil {
		return err
	}
	active, err := boolProp(ctx, g, key, propActive)
	if err != nil {
		return err
	}
	dept, err := stringProp(ctx, g, key, propDept)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "sample.key=%s\n", key)
	fmt.Fprintf(w, "sample.name=%s\n", name)
	fmt.Fprintf(w, "sample.age=%d\n", age)
	fmt.Fprintf(w, "sample.salary=%.2f\n", salary)
	fmt.Fprintf(w, "sample.active=%t\n", active)
	fmt.Fprintf(w, "sample.dept=%s\n", dept)
	return nil
}

// stringProp reads a string-typed property off node key, returning an error if
// the property is missing or not a string — either of which would mean the
// graph does not match the schema this example declares.
func stringProp(ctx context.Context, g *lpg.Graph[string, int64], key, prop string) (string, error) {
	pv, ok, err := g.NodePropertyCtx(ctx, key, prop)
	if err != nil {
		return "", fmt.Errorf("read %q of node %q: %w", prop, key, err)
	}
	if !ok {
		return "", fmt.Errorf("node %q has no %q property", key, prop)
	}
	v, ok := pv.String()
	if !ok {
		return "", fmt.Errorf("property %q on node %q is not a string", prop, key)
	}
	return v, nil
}

// int64Prop reads an int64-typed property off node key.
func int64Prop(ctx context.Context, g *lpg.Graph[string, int64], key, prop string) (int64, error) {
	pv, ok, err := g.NodePropertyCtx(ctx, key, prop)
	if err != nil {
		return 0, fmt.Errorf("read %q of node %q: %w", prop, key, err)
	}
	if !ok {
		return 0, fmt.Errorf("node %q has no %q property", key, prop)
	}
	v, ok := pv.Int64()
	if !ok {
		return 0, fmt.Errorf("property %q on node %q is not an int64", prop, key)
	}
	return v, nil
}

// float64Prop reads a float64-typed property off node key.
func float64Prop(ctx context.Context, g *lpg.Graph[string, int64], key, prop string) (float64, error) {
	pv, ok, err := g.NodePropertyCtx(ctx, key, prop)
	if err != nil {
		return 0, fmt.Errorf("read %q of node %q: %w", prop, key, err)
	}
	if !ok {
		return 0, fmt.Errorf("node %q has no %q property", key, prop)
	}
	v, ok := pv.Float64()
	if !ok {
		return 0, fmt.Errorf("property %q on node %q is not a float64", prop, key)
	}
	return v, nil
}

// boolProp reads a bool-typed property off node key.
func boolProp(ctx context.Context, g *lpg.Graph[string, int64], key, prop string) (bool, error) {
	pv, ok, err := g.NodePropertyCtx(ctx, key, prop)
	if err != nil {
		return false, fmt.Errorf("read %q of node %q: %w", prop, key, err)
	}
	if !ok {
		return false, fmt.Errorf("node %q has no %q property", key, prop)
	}
	v, ok := pv.Bool()
	if !ok {
		return false, fmt.Errorf("property %q on node %q is not a bool", prop, key)
	}
	return v, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Telemetry helpers (mirrors example 26)
// ─────────────────────────────────────────────────────────────────────────────

// readMem returns a memory snapshot after forcing a GC so HeapAlloc reflects
// live (reachable) bytes rather than floating garbage.
func readMem() runtime.MemStats {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m
}

// rate returns count/elapsed in units per second, or 0 for a zero-length
// interval.
func rate(count int, elapsed time.Duration) float64 {
	if elapsed <= 0 {
		return 0
	}
	return float64(count) / elapsed.Seconds()
}

// safeDiv divides a by b, returning 0 when b is 0.
func safeDiv(a, b float64) float64 {
	if b == 0 {
		return 0
	}
	return a / b
}

// humanBytes formats a byte count with a binary (KiB/MiB/GiB) suffix.
func humanBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// ─────────────────────────────────────────────────────────────────────────────
// Realistic-data word lists. Fixed so the dataset is reproducible.
// ─────────────────────────────────────────────────────────────────────────────

// personName assembles a plausible "First Last" name from fixed word lists.
// Names are intentionally allowed to repeat — the unique key is the stable id,
// not the name, which mirrors reality.
func personName(rng *rand.Rand) string {
	return firstNames[rng.Intn(len(firstNames))] + " " + lastNames[rng.Intn(len(lastNames))]
}

// orgName assembles a plausible company name of the form "<Prefix> <Suffix>".
func orgName(rng *rand.Rand) string {
	return orgPrefixes[rng.Intn(len(orgPrefixes))] + " " + orgSuffixes[rng.Intn(len(orgSuffixes))]
}

var firstNames = []string{
	"Olivia", "Liam", "Emma", "Noah", "Ava", "Oliver", "Sophia", "Elijah",
	"Isabella", "James", "Mia", "Lucas", "Charlotte", "Mateo", "Amelia",
	"Ethan", "Harper", "Leo", "Evelyn", "Sebastian", "Abigail", "Daniel",
	"Emily", "Henry", "Ella", "Alexander", "Scarlett", "Jack", "Aria",
	"Benjamin", "Camila", "Theodore", "Luna", "Samuel", "Chloe", "David",
}

var lastNames = []string{
	"Smith", "Johnson", "Williams", "Brown", "Jones", "Garcia", "Miller",
	"Davis", "Rodriguez", "Martinez", "Hernandez", "Lopez", "Gonzalez",
	"Wilson", "Anderson", "Thomas", "Taylor", "Moore", "Jackson", "Martin",
	"Lee", "Perez", "Thompson", "White", "Harris", "Sanchez", "Clark",
}

var orgPrefixes = []string{
	"Acme", "Globex", "Initech", "Umbrella", "Stark", "Wayne", "Hooli",
	"Vandelay", "Wonka", "Cyberdyne", "Tyrell", "Aperture", "Gekko", "Soylent",
}

var orgSuffixes = []string{
	"Industries", "Corp", "Labs", "Systems", "Holdings", "Group", "Partners",
	"Technologies", "Solutions", "Dynamics",
}
