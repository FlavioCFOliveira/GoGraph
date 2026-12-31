package cypher

// paged_scalar_read_3596_test.go — answer equivalence of the unboxed paged
// property reads of rmp #3596.
//
// [pagedRead.nodePropertyScalar] and [pagedFillScalarProperty] decode an inline
// int64, float64, bool, string or Date in place instead of building the boxed
// lpg.PropertyValue. This test pins both to the boxed read they replace, for
// every stored kind and for the encodings at the edges of the fast path: a
// string stored out of line, a non-Date temporal, a Date before the epoch, and
// kinds the fast path never decodes (list, point, bytes, time). The allocation
// gates (columnar_scalar_read_alloc_test.go, date_scalar_alloc_3307_test.go)
// prove the fast path is taken; this test proves it answers the same.
//
// Layer: short.

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// storedValues3596 has a value of every stored kind, and the encodings at the edges of the
// decoding in place.
func storedValues3596() []lpg.PropertyValue {
	return []lpg.PropertyValue{
		lpg.Int64Value(7),
		lpg.Int64Value(1 << 40),
		lpg.Int64Value(math.MinInt64),
		lpg.Float64Value(2.5),
		lpg.Float64Value(math.Copysign(0, -1)),
		lpg.Float64Value(math.Inf(-1)),
		lpg.BoolValue(true),
		lpg.BoolValue(false),
		lpg.StringValue(""),
		lpg.StringValue("héllo"),
		lpg.StringValue(strings.Repeat("x", 5000)), // stored out of line
		lpg.DateValue(time.Date(2013, 5, 17, 0, 0, 0, 0, time.UTC)),
		lpg.DateValue(time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)),
		lpg.TemporalValue(lpg.Temporal{Kind: lpg.TemporalLocalTime, Nanos: 3_600_000_000_000}),
		lpg.TemporalValue(lpg.Temporal{Kind: lpg.TemporalDuration, Months: 1, Days: 2, Seconds: 3, Nanos: 4}),
		lpg.ListValue([]lpg.PropertyValue{lpg.Int64Value(1), lpg.StringValue("a")}),
		lpg.PointValue(lpg.Point{SRID: 7203, X: 1.5, Y: -2}),
		lpg.BytesValue([]byte{0, 1, 2}),
		lpg.TimeValue(time.Unix(1_700_000_000, 5).UTC()),
	}
}

func TestPagedScalarRead_MatchesBoxedRead_3596(t *testing.T) {
	t.Parallel()
	values := storedValues3596()
	g := lpgtest.StringFloat64(t)
	for i, v := range values {
		k := fmt.Sprintf("n%d", i)
		if err := g.AddNode(k); err != nil {
			t.Fatalf("AddNode: %v", err)
		}
		if err := g.SetNodeProperty(k, "v", v); err != nil {
			t.Fatalf("SetNodeProperty %v: %v", v, err)
		}
	}
	ps := pagedOf(portAView(t, g))
	if ps == nil {
		t.Fatal("the read view has no paged seam")
	}
	rd := pagedReader(ps)
	var ids []graph.NodeID
	pagedWalkNodeIDs(ps, func(id graph.NodeID) bool { ids = append(ids, id); return true })
	if len(ids) != len(values) {
		t.Fatalf("walked %d nodes, want %d", len(ids), len(values))
	}
	for _, id := range ids {
		for _, key := range []string{"v", "absent"} {
			pv, found, exists, err := rd.nodeProperty(uint64(id), key)
			if err != nil || !exists {
				t.Fatalf("node %d %q: boxed read exists=%v err=%v", id, key, exists, err)
			}
			sv, sFound, sExists, err := rd.nodePropertyScalar(uint64(id), key)
			if err != nil {
				t.Fatalf("node %d %q: scalar read: %v", id, key, err)
			}
			if sFound != found || sExists != exists {
				t.Fatalf("node %d %q: scalar read found=%v exists=%v, boxed found=%v exists=%v", id, key, sFound, sExists, found, exists)
			}
			if want := lpg.ScalarOf(pv); found && sv != want {
				t.Fatalf("node %d %q (%v): scalar read %#v, boxed read gives %#v", id, key, pv, sv, want)
			}

			dst := exec.NewDynamicChunk(1, 1)
			handled, err := pagedFillScalarProperty(ps, dst, 0, id, key)
			if err != nil || !handled {
				t.Fatalf("node %d %q: fill handled=%v err=%v", id, key, handled, err)
			}
			got := dst.BoxCell(0, 0)
			if !found {
				if !expr.IsNull(got) {
					t.Fatalf("node %d %q: absent property filled %#v, want NULL", id, key, got)
				}
				continue
			}
			want := lpgPropToExpr(pv)
			// %#v, not ==: it compares a NaN or -0 float by its printed form.
			if gs, ws := fmt.Sprintf("%T %#v", got, got), fmt.Sprintf("%T %#v", want, want); gs != ws {
				t.Fatalf("node %d %q: fill %s, boxed read gives %s", id, key, gs, ws)
			}
		}
	}

	// A node that does not exist at the snapshot is not handled, as before.
	missing := ids[len(ids)-1] + 1000
	if handled, err := pagedFillScalarProperty(ps, exec.NewDynamicChunk(1, 1), 0, missing, "v"); err != nil || handled {
		t.Fatalf("missing node: fill handled=%v err=%v, want false, nil", handled, err)
	}
	if _, found, exists, err := rd.nodePropertyScalar(uint64(missing), "v"); err != nil || found || exists {
		t.Fatalf("missing node: scalar read found=%v exists=%v err=%v", found, exists, err)
	}
}
