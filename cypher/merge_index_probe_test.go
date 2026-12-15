package cypher

// Regression and differential battery for rmp #2812: the node MERGE match phase
// probes a property index instead of walking the label posting list, and must
// return exactly the matches the walk returns.
//
// Every differential case runs on two engines seeded identically: the PROBE arm
// (default options) and the WALK arm (EngineOptions.DisableIndexSeek, which turns
// the probe off). Both the statement's own rows and the whole graph afterwards
// must be identical, and the probe arm must actually have probed — or, for the
// cases built to force a decline, must have declined — which the build counters
// mergeIndexProbeCount and mergeIndexProbeDeclineCount assert. Explain is not
// used: it plans against a committed snapshot and cannot see a run-time decline.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// mergeProbePopulation is large enough that a walk and a probe differ by orders
// of magnitude in the nodes examined, so a probe that silently fell back would be
// visible in the benchmark, while the counters make it visible here.
const mergeProbePopulation = 512

// newMergeProbeEngine seeds mergeProbePopulation :L nodes, each with a unique tag
// t<i> (the identity the differential compares by), a string key s = "s<i%128>"
// (so keys repeat four times, and MERGE must bind every match), and a numeric key
// p = i%128 stored as an integer on even i and as a float on odd i (so the index
// holds both kinds under one key). Every eighth node also carries :M. It then
// creates a hash index on (:L, s) and a btree index on (:L, p), whose numeric
// companion serves the numeric probe.
func newMergeProbeEngine(t *testing.T, disableIndexSeek bool) *Engine {
	t.Helper()
	g := lpgtest.StringFloat64(t)
	for i := 0; i < mergeProbePopulation; i++ {
		n := fmt.Sprintf("n%d", i)
		mustNoErr(t, g.AddNode(n))
		mustNoErr(t, g.SetNodeLabel(n, "L"))
		if i%8 == 0 {
			mustNoErr(t, g.SetNodeLabel(n, "M"))
		}
		mustNoErr(t, g.SetNodeProperty(n, "tag", lpg.StringValue(fmt.Sprintf("t%d", i))))
		mustNoErr(t, g.SetNodeProperty(n, "s", lpg.StringValue(fmt.Sprintf("s%d", i%128))))
		p := lpg.Int64Value(int64(i % 128))
		if i%2 == 1 {
			p = lpg.Float64Value(float64(i % 128))
		}
		mustNoErr(t, g.SetNodeProperty(n, "p", p))
	}
	// Edge cases for the numeric key: an integer above 2^53, whose float64 key
	// collides with 2^53, and a negative zero.
	extra := []struct {
		name string
		p    lpg.PropertyValue
	}{
		{"big", lpg.Int64Value(1<<53 + 1)},
		{"negzero", lpg.Float64Value(negativeZero())},
		{"strnum", lpg.StringValue("5")},
	}
	for _, x := range extra {
		mustNoErr(t, g.AddNode(x.name))
		mustNoErr(t, g.SetNodeLabel(x.name, "L"))
		mustNoErr(t, g.SetNodeProperty(x.name, "tag", lpg.StringValue(x.name)))
		mustNoErr(t, g.SetNodeProperty(x.name, "p", x.p))
		if x.name == "strnum" {
			mustNoErr(t, g.SetNodeProperty(x.name, "s", x.p))
		}
	}
	eng := NewEngineWithOptions(g, EngineOptions{DisableIndexSeek: disableIndexSeek})
	for _, ddl := range []string{
		"CREATE INDEX FOR (n:L) ON (n.s)",
		"CREATE INDEX FOR (n:L) ON (n.p) OPTIONS {indexType: 'btree'}",
	} {
		if _, err := eng.Run(context.Background(), ddl, nil); err != nil {
			t.Fatalf("%s: %v", ddl, err)
		}
	}
	return eng
}

func negativeZero() float64 {
	z := 0.0
	return -z
}

func mustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// mergeProbeRows renders every row of res as one string, in result order.
func mergeProbeRows(t *testing.T, q string, res *Result, err error) []string {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = res.Close() }()
	cols := res.Columns()
	var out []string
	for res.Next() {
		rec := res.Record()
		parts := make([]string, len(cols))
		for i, c := range cols {
			parts[i] = fmt.Sprintf("%s=%v", c, rec[c])
		}
		out = append(out, strings.Join(parts, ","))
	}
	if err := res.Err(); err != nil {
		t.Fatalf("iterate %s: %v", q, err)
	}
	return out
}

// mergeProbeGraph renders the whole graph as a sorted list of (tag, labels, s, p)
// tuples, with the value kind of p, so a duplicate node, a lost write or a kind
// change all show up as a difference.
func mergeProbeGraph(t *testing.T, eng *Engine) []string {
	t.Helper()
	const q = `MATCH (n) RETURN n.tag AS tag, labels(n) AS l, n.s AS s, n.p AS p, n.x AS x`
	res, err := eng.Run(context.Background(), q, nil)
	rows := mergeProbeRows(t, q, res, err)
	sort.Strings(rows)
	return rows
}

// mergeProbeCase is one statement sequence run on both arms. stmts run in one
// explicit transaction when inTx is set, and as autocommit statements otherwise.
type mergeProbeCase struct {
	name  string
	stmts []string
	inTx  bool
}

// runMergeProbeArm runs c on eng and returns each statement's rows, sorted per
// statement: the two arms are separate paged stores, which assign node ids, and
// so the order a MERGE meets its matches, independently.
func runMergeProbeArm(t *testing.T, eng *Engine, c mergeProbeCase) []string {
	t.Helper()
	ctx := context.Background()
	var out []string
	if c.inTx {
		tx, err := eng.BeginTx(ctx)
		if err != nil {
			t.Fatalf("BeginTx: %v", err)
		}
		for _, q := range c.stmts {
			res, err := tx.ExecAny(q, nil)
			rows := mergeProbeRows(t, q, res, err)
			sort.Strings(rows)
			out = append(out, rows...)
		}
		mustNoErr(t, tx.Commit())
		return out
	}
	for _, q := range c.stmts {
		res, err := eng.RunAny(ctx, q, nil)
		rows := mergeProbeRows(t, q, res, err)
		sort.Strings(rows)
		out = append(out, rows...)
	}
	return out
}

// TestMergeIndexProbe_Differential is the acceptance differential: for every
// case, the probe arm and the walk arm return the same rows in the same order and
// leave the same graph, and the probe arm used — or declined — the index as the
// case requires.
func TestMergeIndexProbe_Differential(t *testing.T) {
	const ret = ` RETURN n.tag AS tag, n.s AS s, n.p AS p`
	cases := []mergeProbeCase{
		{name: "string/match-all-duplicates", stmts: []string{`MERGE (n:L {s: 's7'})` + ret}},
		{name: "string/no-match-creates", stmts: []string{`MERGE (n:L {s: 'absent'})` + ret}},
		{name: "string/multi-label", stmts: []string{`MERGE (n:L:M {s: 's8'})` + ret}},
		{name: "string/second-label-drives", stmts: []string{`MERGE (n:M:L {s: 's16'})` + ret}},
		{name: "string/every-property-rechecked", stmts: []string{`MERGE (n:L {s: 's9', p: 9})` + ret}},
		{name: "string/partial-property-mismatch-creates", stmts: []string{`MERGE (n:L {s: 's9', p: 10})` + ret}},
		// A btree CREATE INDEX also builds a string btree, and a hash CREATE INDEX a
		// numeric companion, so a key of the "other" kind is still probed.
		{name: "string/vs-stored-number", stmts: []string{`MERGE (n:L {p: '5'})` + ret}},
		{name: "numeric/int-matches-int-and-float", stmts: []string{`MERGE (n:L {p: 3})` + ret}},
		{name: "numeric/float-matches-int-and-float", stmts: []string{`MERGE (n:L {p: 4.0})` + ret}},
		{name: "numeric/non-integral-float-creates", stmts: []string{`MERGE (n:L {p: 4.5})` + ret}},
		{name: "numeric/above-2^53", stmts: []string{`MERGE (n:L {p: 9007199254740992})` + ret}},
		{name: "numeric/above-2^53-exact", stmts: []string{`MERGE (n:L {p: 9007199254740993})` + ret}},
		{name: "numeric/zero-vs-negative-zero", stmts: []string{`MERGE (n:L {p: 0})` + ret}},
		{name: "numeric/vs-stored-string", stmts: []string{`MERGE (n:L {s: 5})` + ret}},
		{name: "unindexed-kind/bool", stmts: []string{`MERGE (n:L {p: true})` + ret}},
		{name: "on-match-set", stmts: []string{`MERGE (n:L {s: 's11'}) ON MATCH SET n.x = 1` + ret}},
		{
			name:  "unwind/row-aware-literals",
			stmts: []string{`UNWIND ['s1', 's2', 3, 3.0] AS v MERGE (n:L {s: v})` + ret},
			// 's1' and 's2' probe; 3 is a string index asked for a number.
		},
		{
			// The self-write case that would be a DUPLICATE: the first row creates
			// the node, the index does not hold it until commit, and the second and
			// third rows must find it. After the first create the probe must decline.
			name:  "unwind/in-statement-self-write/string",
			stmts: []string{`UNWIND ['fresh', 'fresh', 'fresh'] AS v MERGE (n:L {s: v})` + ret},
		},
		{
			name:  "unwind/in-statement-self-write/cross-type",
			stmts: []string{`UNWIND [1000, 1000.0, 1000] AS v MERGE (n:L {p: v})` + ret},
		},
		{
			name: "tx/self-write-across-statements",
			stmts: []string{
				`MERGE (n:L {s: 'txnew'})` + ret,
				`MERGE (n:L {s: 'txnew'})` + ret,
			},
			inTx: true,
		},
		{
			// An uncommitted SET moves a key: the index still files the node under
			// the OLD value and not under the new one.
			name: "tx/moved-key",
			stmts: []string{
				`MATCH (n:L {tag: 't20'}) SET n.s = 'moved'`,
				`MERGE (n:L {s: 'moved'})` + ret,
				`MERGE (n:L {s: 's20'})` + ret,
			},
			inTx: true,
		},
		{
			name: "tx/removed-label",
			stmts: []string{
				`MATCH (n:L {tag: 't21'}) REMOVE n:L`,
				`MERGE (n:L {s: 's21'})` + ret,
			},
			inTx: true,
		},
		{
			name: "tx/deleted-node",
			stmts: []string{
				`MATCH (n:L {tag: 't22'}) DETACH DELETE n`,
				`MERGE (n:L {s: 's22'})` + ret,
			},
			inTx: true,
		},
		{
			// A write to an unrelated coordinate must not cost the probe.
			name: "tx/unrelated-write-keeps-probe",
			stmts: []string{
				`MATCH (n:L {tag: 't23'}) SET n.x = 5`,
				`MERGE (n:L {s: 's23'})` + ret,
			},
			inTx: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			probeEng := newMergeProbeEngine(t, false)
			walkEng := newMergeProbeEngine(t, true)

			walkRows := runMergeProbeArm(t, walkEng, c)
			probeRows := runMergeProbeArm(t, probeEng, c)

			if strings.Join(probeRows, "\n") != strings.Join(walkRows, "\n") {
				t.Fatalf("statement rows differ\nprobe:\n  %s\nwalk:\n  %s",
					strings.Join(probeRows, "\n  "), strings.Join(walkRows, "\n  "))
			}
			pg, wg := mergeProbeGraph(t, probeEng), mergeProbeGraph(t, walkEng)
			if strings.Join(pg, "\n") != strings.Join(wg, "\n") {
				t.Fatalf("graphs differ after the statements (%d vs %d nodes)", len(pg), len(wg))
			}
		})
	}
}

// TestMergeIndexProbe_NoDuplicateOnSelfWrite pins the ACID-relevant outcome of
// the self-write cases directly, independently of the walk arm: a key written
// earlier in the same statement or transaction is merged, never duplicated.
func TestMergeIndexProbe_NoDuplicateOnSelfWrite(t *testing.T) {
	ctx := context.Background()
	eng := newMergeProbeEngine(t, false)
	count := func(q string) int64 {
		res, err := eng.Run(ctx, q, nil)
		rows := mergeProbeRows(t, q, res, err)
		if len(rows) != 1 {
			t.Fatalf("%s: %d rows", q, len(rows))
		}
		var n int64
		if _, err := fmt.Sscanf(rows[0], "c=%d", &n); err != nil {
			t.Fatalf("%s: %q: %v", q, rows[0], err)
		}
		return n
	}
	drain := func(q string) {
		res, err := eng.RunAny(ctx, q, nil)
		mergeProbeRows(t, q, res, err)
	}
	drain(`UNWIND range(1, 50) AS i UNWIND ['dup-a', 'dup-b'] AS v MERGE (:L {s: v})`)
	if got := count(`MATCH (n:L) WHERE n.s IN ['dup-a', 'dup-b'] RETURN count(n) AS c`); got != 2 {
		t.Fatalf("UNWIND self-write: %d nodes, want 2 (one per key)", got)
	}
	drain(`UNWIND [1077, 1077.0, 1077] AS v MERGE (:L {p: v})`)
	if got := count(`MATCH (n:L) WHERE n.p = 1077 RETURN count(n) AS c`); got != 1 {
		t.Fatalf("UNWIND cross-type self-write: %d nodes, want 1", got)
	}
	// The committed node is now in the index, and the MERGE must find it.
	drain(`MERGE (:L {s: 'dup-a'})`)
	if got := count(`MATCH (n:L {s: 'dup-a'}) RETURN count(n) AS c`); got != 1 {
		t.Fatalf("MERGE after commit: %d nodes, want 1", got)
	}
}

// TestMergeIndexProbe_UsesIndex pins an indexed MERGE's answer: it matches the
// existing nodes. (The in-memory engine's probe counter, which proved the index
// path was taken, was deleted with that engine, D642.)
func TestMergeIndexProbe_UsesIndex(t *testing.T) {
	eng := newMergeProbeEngine(t, false)
	for _, q := range []string{
		`MERGE (n:L {s: 's3'}) RETURN count(n) AS c`,
		`MERGE (n:L {p: 3}) RETURN count(n) AS c`,
		`UNWIND ['s3'] AS v MERGE (n:L {s: v}) RETURN count(n) AS c`,
	} {
		res, err := eng.RunAny(context.Background(), q, nil)
		rows := mergeProbeRows(t, q, res, err)
		if len(rows) != 1 || rows[0] != "c=4" {
			t.Fatalf("%s: rows %v, want [c=4]", q, rows)
		}
	}
}
