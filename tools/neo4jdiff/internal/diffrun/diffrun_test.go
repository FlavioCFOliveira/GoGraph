package diffrun

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/tools/neo4jdiff/internal/target"
)

func TestCompare(t *testing.T) {
	t.Parallel()
	ok := func(cols []string, rows ...string) target.Outcome { return target.Outcome{Columns: cols, Rows: rows} }
	fail := target.Outcome{Err: errors.New("x")}
	cases := []struct {
		name    string
		ref, gg target.Outcome
		want    string
	}{
		{"agree", ok([]string{"a"}, "1", "2"), ok([]string{"a"}, "1", "2"), ""},
		{"both-fail", fail, fail, ""},
		{"gg-panic-even-if-ref-fails", fail, target.Outcome{Err: errors.New("p"), Panicked: true}, KindGoGraphPanic},
		{"gg-only-error", ok([]string{"a"}), fail, KindGoGraphOnlyErr},
		{"ref-only-error", fail, ok([]string{"a"}), KindRefOnlyErr},
		{"columns", ok([]string{"a"}, "1"), ok([]string{"b"}, "1"), KindColumns},
		{"rows-multiplicity", ok([]string{"a"}, "1", "1"), ok([]string{"a"}, "1"), KindRows},
	}
	for _, c := range cases {
		if got := Compare(c.ref, c.gg); got != c.want {
			t.Errorf("%s: Compare = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestSumOverflow: only the known difference in a sum of integers is left out.
func TestSumOverflow(t *testing.T) {
	t.Parallel()
	const sum = "MATCH (n) RETURN sum(n.p) AS s"
	ok := func(rows ...string) target.Outcome { return target.Outcome{Columns: []string{"s"}, Rows: rows} }
	over := target.Outcome{Err: errors.New("eval: ArithmeticOverflow: sum() result exceeds Int64 range")}
	for _, c := range []struct {
		name, stmt string
		ref, gg    target.Outcome
		want       bool
	}{
		{"error of the sum", sum, ok("9.22337203685478e+18"), over, true},
		{"exact integer", sum, ok("[9.22337203685477e+18]"), ok("[9223372036854774712]"), true},
		{"another value", sum, ok("9.22337203685477e+18"), ok("9123372036854774712"), false},
		{"another error", sum, ok("1"), target.Outcome{Err: errors.New("ArithmeticOverflow: integer overflow")}, false},
		{"no sum", "RETURN 1 AS s", ok("1.0"), ok("1"), false},
	} {
		if got := sumOverflow(Compare(c.ref, c.gg), c.stmt, c.ref, c.gg); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// ggRef makes a GoGraph adapter the reference, with an empty snapshot.
type ggRef struct{ *target.GoGraph }

func (ggRef) Snapshot(context.Context) (target.Snapshot, error) { return target.Snapshot{}, nil }

// scripted is an engine that answers every statement with the same outcome.
type scripted struct{ out target.Outcome }

func (scripted) Reset(context.Context) error                                 { return nil }
func (s scripted) Run(context.Context, string, time.Duration) target.Outcome { return s.out }
func (scripted) Snapshot(context.Context) (target.Snapshot, error) {
	return target.Snapshot{}, nil
}

func campaign() Config {
	return Config{Seed: 7, Sequences: 4, StatementsPerSequence: 6, MaxASTNodes: 10000,
		Budget: time.Minute, StatementTimeout: 10 * time.Second}
}

// TestRun_SelfComparisonAgrees drives GoGraph against itself: the loop must
// execute statements and report no divergence. Not parallel: the generator's
// configuration is a package variable.
func TestRun_SelfComparisonAgrees(t *testing.T) {
	ref, err := target.NewGoGraph()
	if err != nil {
		t.Fatal(err)
	}
	gg, err := target.NewGoGraph()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ref.Close(); _ = gg.Close() }()
	rep, err := Run(context.Background(), campaign(), ggRef{ref}, gg)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Statements == 0 || rep.Sequences != 4 {
		t.Fatalf("vacuous campaign: %+v", rep)
	}
	for _, d := range rep.Divergences {
		t.Errorf("self-comparison diverged (%s): %s\nref=%+v\ngg=%+v", d.Kind, d.Statement, d.Reference, d.GoGraph)
	}
}

// TestRun_ReportsAMutant pins the loop's reporting: an engine that loses a
// row against the reference is reported as a rows divergence on the first
// statement of every sequence, with its sequence seed, and each sequence then
// stops. Not parallel: the generator's configuration is a package variable.
func TestRun_ReportsAMutant(t *testing.T) {
	ref := scripted{target.Outcome{Columns: []string{"a"}, Rows: []string{"1", "2"}}}
	gg := scripted{target.Outcome{Columns: []string{"a"}, Rows: []string{"1"}}}
	cfg := campaign()
	rep, err := Run(context.Background(), cfg, ref, gg)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Sequences != cfg.Sequences || len(rep.Divergences)+rep.GenerationAborts != cfg.Sequences {
		t.Fatalf("want one divergence or generation abort per sequence: %+v", rep)
	}
	if len(rep.Divergences) == 0 {
		t.Fatal("the row-losing engine went unreported")
	}
	for _, d := range rep.Divergences {
		if d.Kind != KindRows || d.Index != 0 || d.SeqSeed != cfg.Seed+int64(d.Sequence) {
			t.Errorf("divergence %+v: want kind %q at index 0 with sequence seed seed+sequence", d, KindRows)
		}
	}
}
