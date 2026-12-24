package portalbase

import (
	"context"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// relCounter is a [sink] that counts the relationships into each node, by type and
// label of the source.
type relCounter map[relInto]int64

type relInto struct{ typ, srcLabel, dst string }

func (relCounter) node(string, string, []prop) error { return nil }
func (relCounter) setProps(string, []prop) error     { return nil }
func (c relCounter) edge(src, dst, typ string, _ []prop) error {
	label, _, _ := strings.Cut(src, ":")
	c[relInto{typ, label, dst}]++
	return nil
}

// TestQ005GoldenMatchesRecords checks the golden entries of Q005 against the
// relationships the loader emits. The query does not run: the golden file once held
// counts of 0 that the engine had returned, and a comparison with the engine confirmed
// them (rmp #3891). The engine only draws the entities the question is asked for.
func TestQ005GoldenMatchesRecords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := questionFixture(t)
	truth, err := GenerateSynthetic(t.TempDir(), DefaultSyntheticSpec(questionsSeed))
	if err != nil {
		t.Fatal(err)
	}
	into := relCounter{}
	if _, err := load(ctx, truth.Dataset, into, DefaultDecoders); err != nil {
		t.Fatal(err)
	}
	q, err := lookupQuestion("Q005")
	if err != nil {
		t.Fatal(err)
	}
	gf, err := sectionGolden('A')
	if err != nil {
		t.Fatal(err)
	}
	var dr drawer
	counted := int64(0)
	for item := range int64(goldenItems) {
		d, err := dr.draw(s, q, perf.Worker{Width: 1, Iter: item})
		if err != nil {
			t.Fatal(err)
		}
		args, err := q.args(&d)
		if err != nil {
			t.Fatal(err)
		}
		key := args["entity"].(expr.StringValue)
		r := qResult{rows: 1, cols: []string{"key"}, vals: []expr.Value{key}}
		for _, c := range []struct{ col, typ, label string }{
			{"asBuyer", "AWARDED_BY", "Contract"},
			{"asSupplier", "AWARDED_TO", "Contract"},
			{"asBidder", "HAD_BIDDER", "Contract"},
			{"asInvited", "INVITED", "Contract"},
			{"asSubcontractor", "SUBCONTRACTED_TO", "Modification"},
			{"registryRows", "DESCRIBES", "RegistryEntry"},
		} {
			n := into[relInto{c.typ, c.label, nodeID("Entity", string(key))}]
			counted += n
			r.cols, r.vals = append(r.cols, c.col), append(r.vals, expr.IntegerValue(n))
		}
		if err := gf.check(goldenScope(questionsSeed), goldenName("Q005", d.Item), digestResult(s.graph, q, &r)); err != nil {
			t.Errorf("entity %s: the records give %v: %v", key, r.vals, err)
		}
	}
	if counted == 0 {
		t.Error("no relationship was counted: the check proves nothing")
	}
}
