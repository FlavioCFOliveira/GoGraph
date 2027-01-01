package tck_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cucumber/godog"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/procs"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// tckPagedCacheBytes is the page-cache arena of each scenario's paged store.
// TCK graphs hold at most a few hundred records, so 4 MiB (256 frames) keeps
// every scenario resident while 3,897 stores open and close in sequence.
const tckPagedCacheBytes = 4 << 20

// scenarioConfig is the configuration every scenario of one suite run opens
// its store and engine with. It is a value owned by the suite that builds it
// ([newScenarioConfig]): TestTCKExecution uses [defaultScenarioConfig], and
// TestTCKRandomConfig a configuration drawn by internal/testfw/engcfg. It is
// shared by pointer and never modified once built, so the worlds of one suite
// read it without synchronisation.
type scenarioConfig struct {
	store  store.Options[string, float64]
	paged  paged.Options
	engine cypher.EngineOptions
	// template is the data directory of an empty paged store created with
	// store and paged and closed cleanly; every scenario opens a copy of it.
	template string
}

// newScenarioConfig returns the configuration of one suite run and creates
// its template store: one empty paged store opened with so and po and closed,
// in a directory under os.TempDir that t's cleanup removes. po and eo are
// copied.
//
// Creating a paged store (bulk build of the six page files, statistics and
// checkpoint) cost 159.6 s of the 194.7 s TestTCKExecution run under -race,
// 82 % of it, once per scenario; opening a copy of a closed empty store costs
// about 40 % of a creation (rmp #3707). Each scenario still gets its own empty
// store, opened through the regular open and recovery path with the suite's
// options, so no scenario observes another's state.
func newScenarioConfig(t testing.TB, so store.Options[string, float64], po *paged.Options, eo *cypher.EngineOptions) *scenarioConfig {
	t.Helper()
	dir, err := os.MkdirTemp("", "tck-template-")
	if err != nil {
		t.Fatalf("tck: template store directory: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Errorf("tck: remove template store: %v", err)
		}
	})
	cfg := &scenarioConfig{store: so, paged: *po, engine: *eo, template: filepath.Join(dir, "db")}
	o, err := store.OpenPaged(cfg.template, cfg.store, &cfg.paged)
	if err != nil {
		t.Fatalf("tck: create template store: %v", err)
	}
	if err := o.CloseCtx(context.Background()); err != nil {
		t.Fatalf("tck: close template store: %v", err)
	}
	return cfg
}

// defaultScenarioConfig returns the configuration of TestTCKExecution: the
// string codec, a no-fsync paged store with a [tckPagedCacheBytes] page cache,
// and [tckEngineOptions].
func defaultScenarioConfig(t testing.TB) *scenarioConfig {
	t.Helper()
	return newScenarioConfig(t,
		store.Options[string, float64]{Codec: txn.NewStringCodec()},
		&paged.Options{NoSync: true, PageCacheBytes: tckPagedCacheBytes},
		new(tckEngineOptions()))
}

// openScenarioEngine opens the scenario's graph and engine on a fresh copy of
// cfg's template store (store.OpenPaged, rmp #3483, #3707), and returns the
// opened store and its directory, which [world.closeStore] closes and removes.
// The directory is created under os.TempDir, so TMPDIR places it (the RAM
// drive under the project's test rules).
func openScenarioEngine(cfg *scenarioConfig) (*lpg.Graph[string, float64], *cypher.Engine, *store.Opened[string, float64], string, error) {
	dir, err := os.MkdirTemp("", "tck-paged-")
	if err != nil {
		return nil, nil, nil, "", fmt.Errorf("tck: paged store directory: %w", err)
	}
	db := filepath.Join(dir, "db")
	if err := copyTree(cfg.template, db); err != nil {
		return nil, nil, nil, "", errors.Join(fmt.Errorf("tck: copy template store: %w", err), os.RemoveAll(dir))
	}
	o, err := store.OpenPaged(db, cfg.store, &cfg.paged)
	if err != nil {
		return nil, nil, nil, "", errors.Join(fmt.Errorf("tck: open paged store: %w", err), os.RemoveAll(dir))
	}
	g := o.Graph()
	return g, cypher.NewEngineWithOptions(g, cfg.engine), o, dir, nil
}

// copyTree copies the directory tree src to dst, which must not exist:
// directories with mode 0o700, regular files with mode 0o600. Any other file
// type is refused.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.Mkdir(target, 0o700)
		case d.Type().IsRegular():
			return copyFile(path, target)
		}
		return fmt.Errorf("%s: not a regular file or directory", path)
	})
}

// copyFile copies the regular file src to the new file dst.
func copyFile(src, dst string) (err error) {
	in, err := os.Open(src) //nolint:gosec // G304: src is a file of the suite's own template store under os.TempDir, never external input
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, in.Close()) }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: dst is a new file in the scenario's own temporary directory, never external input
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		return errors.Join(err, out.Close())
	}
	return out.Close()
}

// tckEngineOptions returns the EngineOptions every scenario engine is built with.
//
// GOGRAPH_TCK_CYCLIC_INTERSECT=1 turns on the fused cyclic expand (#2157) for the
// WHOLE suite. That switch exists because #2157's acceptance criteria require the
// TCK green with the operator BOTH enabled and disabled, and the flag defaults off
// — so without it the suite could only ever exercise the disabled arm.
//
// The switch is not cosmetic. SPIKE #2155 verified the TCK holds no directed cycle
// over three or more distinct node variables, but it DOES hold 2-cycles
// (Match3 [17], [18]; Match6), and 2-cycles fuse — so the operator genuinely
// engages under this switch and the enabled run is real coverage rather than a
// second copy of the disabled one.
//
//	GOGRAPH_TCK_CYCLIC_INTERSECT=1 go test ./cypher/tck/ -run TestTCKExecution
func tckEngineOptions() cypher.EngineOptions {
	return cypher.EngineOptions{
		EnableCyclicIntersect: os.Getenv("GOGRAPH_TCK_CYCLIC_INTERSECT") == "1",
	}
}

// world holds per-scenario execution state for the godog TCK runner.
// A fresh world is created for each scenario via [newWorld].
//
// world is NOT safe for concurrent use.
type world struct {
	// cfg configures every store and engine the world opens, including the
	// fresh pair of each later "an empty graph" step.
	cfg *scenarioConfig

	g      *lpg.Graph[string, float64]
	eng    *cypher.Engine
	result *cypher.Result

	// opened and dir are the scenario's paged store and its directory; nil
	// and empty on the legacy engine. openErr is the error of the last
	// [openScenarioEngine]; it fails every step that needs the engine.
	opened  *store.Opened[string, float64]
	dir     string
	openErr error

	err    error
	params map[string]any

	// inconclusiveRecorded is set once this scenario has already been counted as
	// inconclusive. A scenario runs several queries (setup plus the test query),
	// and counting each timed-out query separately made the credit in
	// tckGateCheck exceed the scenario total — measured at 3897 "inconclusive"
	// against 3897 scenarios, which is how the demonstration caught it (rmp #2568).
	inconclusiveRecorded bool

	// queryCancel cancels the context used by the last whenExecutingQuery call.
	// It is used to abort result iteration if the engine goroutines hang.
	queryCancel context.CancelFunc

	// counters are the write effects the test query applied (Result.Counters),
	// nil when it failed or wrote nothing. openCypher's side-effect spec
	// tracks ADDITIONS and REMOVALS separately (not net change), which the
	// counters do.
	counters *exec.QueryCounters

	// pristine is true from [newWorld] until the scenario's first step ends:
	// the graph and engine are then exactly what "an empty graph" would build,
	// so that step keeps them instead of allocating a second pair.
	pristine bool
}

// newWorld allocates a fresh world backed by an empty directed graph on a
// store and engine configured by cfg.
func newWorld(cfg *scenarioConfig) *world {
	w := &world{cfg: cfg, pristine: true}
	w.g, w.eng, w.opened, w.dir, w.openErr = openScenarioEngine(cfg)
	return w
}

// closeStore closes the world's paged store, if any, and removes its
// directory. The open result is closed only after the last result set: the
// caller cancels the query and closes w.result first.
func (w *world) closeStore() error {
	if w.opened == nil {
		return nil
	}
	err := errors.Join(w.opened.CloseCtx(context.Background()), os.RemoveAll(w.dir))
	w.opened, w.dir = nil, ""
	if err != nil {
		return fmt.Errorf("tck: close paged store: %w", err)
	}
	return nil
}

// release cancels the last query, closes the scenario's store and drops every
// reference the world holds, so the scenario's graph and engine can be
// collected once it ends; godog keeps the step closures, and therefore w
// itself, until the suite ends. It returns the store's close error.
func (w *world) release() error {
	if w.queryCancel != nil {
		w.queryCancel()
	}
	if w.result != nil {
		// The scenario's verdict is already decided; the result is closed only
		// so that the store below closes with no open read.
		_ = w.result.Close()
	}
	err := w.closeStore()
	*w = world{}
	return err
}

// ─────────────────────────────────────────────────────────────────────────────
// Given steps
// ─────────────────────────────────────────────────────────────────────────────

// givenAnEmptyGraph resets the world to a fresh empty graph. A pristine world
// already holds one, built by [newWorld], and is kept.
func (w *world) givenAnEmptyGraph(_ context.Context) error {
	if w.pristine {
		return w.openErr
	}
	if w.queryCancel != nil {
		w.queryCancel()
		w.queryCancel = nil
	}
	if w.result != nil {
		// A result from an earlier step is never read again once the graph is
		// replaced; it is closed so the old store closes with no open read.
		_ = w.result.Close()
	}
	if err := w.closeStore(); err != nil {
		return err
	}
	w.g, w.eng, w.opened, w.dir, w.openErr = openScenarioEngine(w.cfg)
	if w.openErr != nil {
		return w.openErr
	}
	w.result = nil
	w.err = nil
	w.params = nil
	return nil
}

// givenAnyGraph is a no-op — the existing graph (empty by default) is used.
func (w *world) givenAnyGraph(_ context.Context) error { return w.openErr }

// givenBinaryTree1 builds the canonical openCypher TCK binary-tree-1 graph.
// 13 nodes (a:A + b1..b4:X + c11..c42:X), edges :KNOWS / :FOLLOWS / :FRIEND.
// Source: github.com/opencypher/openCypher tck/graphs/binary-tree-1/binary-tree-1.cypher
func (w *world) givenBinaryTree1(ctx context.Context) error {
	if err := w.givenAnEmptyGraph(ctx); err != nil {
		return err
	}
	return w.runSetup(ctx, `
CREATE (a:A {name: 'a'})
CREATE (b1:X {name: 'b1'})
CREATE (b2:X {name: 'b2'})
CREATE (b3:X {name: 'b3'})
CREATE (b4:X {name: 'b4'})
CREATE (c11:X {name: 'c11'})
CREATE (c12:X {name: 'c12'})
CREATE (c21:X {name: 'c21'})
CREATE (c22:X {name: 'c22'})
CREATE (c31:X {name: 'c31'})
CREATE (c32:X {name: 'c32'})
CREATE (c41:X {name: 'c41'})
CREATE (c42:X {name: 'c42'})
CREATE (a)-[:KNOWS]->(b1)
CREATE (a)-[:KNOWS]->(b2)
CREATE (a)-[:FOLLOWS]->(b3)
CREATE (a)-[:FOLLOWS]->(b4)
CREATE (b1)-[:FRIEND]->(c11)
CREATE (b1)-[:FRIEND]->(c12)
CREATE (b2)-[:FRIEND]->(c21)
CREATE (b2)-[:FRIEND]->(c22)
CREATE (b3)-[:FRIEND]->(c31)
CREATE (b3)-[:FRIEND]->(c32)
CREATE (b4)-[:FRIEND]->(c41)
CREATE (b4)-[:FRIEND]->(c42)
CREATE (b1)-[:FRIEND]->(b2)
CREATE (b2)-[:FRIEND]->(b3)
CREATE (b3)-[:FRIEND]->(b4)
CREATE (b4)-[:FRIEND]->(b1)
`)
}

// givenBinaryTree2 builds the canonical openCypher TCK binary-tree-2 graph.
// Same topology as binary-tree-1 but the cN2 leaves (c12, c22, c32, c42)
// carry label :Y instead of :X.
// Source: github.com/opencypher/openCypher tck/graphs/binary-tree-2/binary-tree-2.cypher
func (w *world) givenBinaryTree2(ctx context.Context) error {
	if err := w.givenAnEmptyGraph(ctx); err != nil {
		return err
	}
	return w.runSetup(ctx, `
CREATE (a:A {name: 'a'})
CREATE (b1:X {name: 'b1'})
CREATE (b2:X {name: 'b2'})
CREATE (b3:X {name: 'b3'})
CREATE (b4:X {name: 'b4'})
CREATE (c11:X {name: 'c11'})
CREATE (c12:Y {name: 'c12'})
CREATE (c21:X {name: 'c21'})
CREATE (c22:Y {name: 'c22'})
CREATE (c31:X {name: 'c31'})
CREATE (c32:Y {name: 'c32'})
CREATE (c41:X {name: 'c41'})
CREATE (c42:Y {name: 'c42'})
CREATE (a)-[:KNOWS]->(b1)
CREATE (a)-[:KNOWS]->(b2)
CREATE (a)-[:FOLLOWS]->(b3)
CREATE (a)-[:FOLLOWS]->(b4)
CREATE (b1)-[:FRIEND]->(c11)
CREATE (b1)-[:FRIEND]->(c12)
CREATE (b2)-[:FRIEND]->(c21)
CREATE (b2)-[:FRIEND]->(c22)
CREATE (b3)-[:FRIEND]->(c31)
CREATE (b3)-[:FRIEND]->(c32)
CREATE (b4)-[:FRIEND]->(c41)
CREATE (b4)-[:FRIEND]->(c42)
CREATE (b1)-[:FRIEND]->(b2)
CREATE (b2)-[:FRIEND]->(b3)
CREATE (b3)-[:FRIEND]->(b4)
CREATE (b4)-[:FRIEND]->(b1)
`)
}

// ─────────────────────────────────────────────────────────────────────────────
// And steps
// ─────────────────────────────────────────────────────────────────────────────

// havingExecuted runs a setup query and drains its result.
// Errors during setup are returned immediately (they are setup failures,
// not scenario-level expected errors).
func (w *world) havingExecuted(ctx context.Context, query *godog.DocString) error {
	return w.runSetup(ctx, query.Content)
}

// parametersAre parses the Gherkin table (key | value rows) into w.params.
// The table has no header: each row is a name/value pair where value is a
// Cypher-literal string. The values are parsed best-effort: integers,
// booleans, and quoted strings are detected; everything else is kept as a
// string.
func (w *world) parametersAre(_ context.Context, table *godog.Table) error {
	m := make(map[string]any, len(table.Rows))
	for _, row := range table.Rows {
		if len(row.Cells) < 2 {
			continue
		}
		key := strings.TrimSpace(row.Cells[0].Value)
		raw := strings.TrimSpace(row.Cells[1].Value)
		m[key] = parseCypherLiteral(raw)
	}
	w.params = m
	return nil
}

// parseCypherLiteral converts a raw Gherkin cell value to a Go primitive
// suitable for passing to [cypher.Engine.RunAny].
func parseCypherLiteral(s string) any {
	s = strings.TrimSpace(s)
	// Boolean
	switch s {
	case "true":
		return true
	case "false":
		return false
	case "null":
		return nil
	}
	// Integer
	var i int64
	if _, err := fmt.Sscanf(s, "%d", &i); err == nil && fmt.Sprintf("%d", i) == s {
		return i
	}
	// Float
	var f float64
	if _, err := fmt.Sscanf(s, "%f", &f); err == nil {
		return f
	}
	// Single-quoted string → strip quotes
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return unescapeCypherString(s[1 : len(s)-1])
	}
	// Double-quoted string → strip quotes
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return unescapeCypherString(s[1 : len(s)-1])
	}
	// List literal: [e1, e2, …]
	if len(s) >= 2 && s[0] == '[' && s[len(s)-1] == ']' {
		return parseCypherList(s[1 : len(s)-1])
	}
	// Map literal: {k1: v1, k2: v2, …}
	if len(s) >= 2 && s[0] == '{' && s[len(s)-1] == '}' {
		return parseCypherMap(s[1 : len(s)-1])
	}
	return s
}

// unescapeCypherString handles common Cypher string escape sequences.
func unescapeCypherString(s string) string {
	return strings.NewReplacer(`\'`, `'`, `\"`, `"`, `\\`, `\`).Replace(s)
}

// parseCypherList parses the inner content of a Cypher list literal
// (everything between the outer brackets) into a []any.
func parseCypherList(inner string) []any {
	parts := splitTopLevelCypherCommas(inner)
	result := make([]any, 0, len(parts))
	for _, p := range parts {
		if p != "" {
			result = append(result, parseCypherLiteral(p))
		}
	}
	return result
}

// parseCypherMap parses the inner content of a Cypher map literal
// (everything between the outer braces) into a map[string]any.
func parseCypherMap(inner string) map[string]any {
	parts := splitTopLevelCypherCommas(inner)
	result := make(map[string]any, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		// Split on the first top-level colon.
		colonIdx := topLevelColonIdx(p)
		if colonIdx < 0 {
			continue
		}
		key := strings.TrimSpace(p[:colonIdx])
		val := strings.TrimSpace(p[colonIdx+1:])
		result[key] = parseCypherLiteral(val)
	}
	return result
}

// splitTopLevelCypherCommas splits s on commas not nested inside brackets or
// braces, returning trimmed tokens.
func splitTopLevelCypherCommas(s string) []string {
	var parts []string
	depth := 0
	inStr := false
	strChar := byte(0)
	start := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inStr {
			if ch == '\\' {
				i++ // skip escaped char
				continue
			}
			if ch == strChar {
				inStr = false
			}
			continue
		}
		switch ch {
		case '\'', '"':
			inStr = true
			strChar = ch
		case '[', '{':
			depth++
		case ']', '}':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, strings.TrimSpace(s[start:i]))
				start = i + 1
			}
		}
	}
	if tail := strings.TrimSpace(s[start:]); tail != "" {
		parts = append(parts, tail)
	}
	return parts
}

// topLevelColonIdx returns the index of the first colon in s that is not
// inside brackets, braces, or a quoted string. Returns -1 if not found.
func topLevelColonIdx(s string) int {
	depth := 0
	inStr := false
	strChar := byte(0)
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inStr {
			if ch == '\\' {
				i++
				continue
			}
			if ch == strChar {
				inStr = false
			}
			continue
		}
		switch ch {
		case '\'', '"':
			inStr = true
			strChar = ch
		case '[', '{':
			depth++
		case ']', '}':
			depth--
		case ':':
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// thereExistsAProcedure parses a TCK procedure declaration and registers
// the procedure on the world's engine so subsequent CALL invocations
// resolve against the declared signature and result table.
//
// Accepted signature forms:
//
//	test.doNothing() :: ()
//	test.my.proc(name :: STRING?, id :: INTEGER?) :: (city :: STRING?, country_code :: INTEGER?)
//
// The result table (when present) lists rows with input columns followed
// by output columns. Calls filter on the input columns and yield the
// matching output columns. Procedures with empty output (e.g. doNothing)
// are registered with an impl that always returns no rows; the
// exec.ProcedureCallOp's void-proc passthrough preserves the driver row.
//
// Duplicate registrations within a single scenario are tolerated as
// idempotent: TCK backgrounds sometimes declare the same procedure on
// multiple Given/And lines.
func (w *world) thereExistsAProcedure(_ context.Context, sig string, table *godog.Table) error {
	if w.openErr != nil {
		return w.openErr
	}
	parsed, err := parseProcedureSignature(sig)
	if err != nil {
		return fmt.Errorf("there exists a procedure: %w", err)
	}
	impl, err := buildProcImplFromTable(&parsed, table)
	if err != nil {
		return fmt.Errorf("there exists a procedure %q: %w", parsed.fqn(), err)
	}
	if regErr := w.eng.Procs().Register(parsed.Signature, impl); regErr != nil {
		if errors.Is(regErr, procs.ErrProcAlreadyExists) {
			return nil
		}
		return fmt.Errorf("register %q: %w", parsed.fqn(), regErr)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Helpers
// ─────────────────────────────────────────────────────────────────────────────

// runSetup executes a Cypher query that is part of scenario setup (Given /
// havingExecuted). It drains the result set fully and closes it. Errors are
// propagated to the caller.
//
// Panics from the engine are recovered and returned as errors so that the
// godog scenario fails gracefully.
func (w *world) runSetup(ctx context.Context, query string) (retErr error) {
	if w.openErr != nil {
		return w.openErr
	}
	defer func() {
		if r := recover(); r != nil {
			retErr = fmt.Errorf("setup panic: %v", r)
		}
	}()
	res, err := w.eng.RunInTxAny(ctx, query, nil)
	if err != nil {
		return fmt.Errorf("setup query failed: %w", err)
	}
	for res.Next() {
		// drain
	}
	if err := res.Err(); err != nil {
		_ = res.Close() // best-effort cleanup after drain error
		return fmt.Errorf("setup query iteration: %w", err)
	}
	return res.Close()
}
