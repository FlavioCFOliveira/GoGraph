package anomaly_test

// aborted_test.go — versions written by aborted transactions stay out of the
// version order (rmp #3748).
//
// Adya's version order is over committed versions. When an aborted writer's
// version sat between two committed versions of a key, the ww edge joining
// them and the rw edge of a reader of the earlier one both pointed at the
// aborted transaction and were dropped, so a cycle through that key came back
// CLEAN. Each history below closes a G-single cycle only through such a key;
// a read of the aborted version itself must still be named G1a.

import (
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/anomaly"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestAbortedVersionsLeaveTheVersionOrder(t *testing.T) {
	testfw.Begin(t)
	cases := []struct {
		name string
		h    *anomaly.History
		want anomaly.Phenomenon
	}{
		{
			// Lost update with an aborted write between the two committed
			// ones: x1 (T9), x3 (T1), x4 (T3, aborted), x5 (T2). T2 read x1,
			// so T2 -rw-> T1; the cycle closes through T1 -ww-> T2, which
			// exists only once x4 leaves the order between x3 and x5.
			name: "ww edge across an aborted version",
			h: &anomaly.History{Txns: []anomaly.Txn{
				tx(9, 1, 1, wt("x", 1)),
				tx(1, 10, 30, rd("x", 1), wt("x", 3)),
				aborted(3, 35, wt("x", 4)),
				tx(2, 10, 50, rd("x", 1), wt("x", 5)),
			}},
			want: anomaly.GSingle,
		},
		{
			// T1 read x1 and the next committed version, x3, is T2's; the
			// aborted x2 sits in between. T1 -rw(x)-> T2 exists only once x2
			// leaves the order; T2 -wr(y)-> T1 closes the cycle.
			name: "rw edge across an aborted version",
			h: &anomaly.History{Txns: []anomaly.Txn{
				tx(9, 1, 1, wt("x", 1), wt("y", 1)),
				aborted(3, 5, wt("x", 2)),
				tx(2, 10, 40, wt("x", 3), wt("y", 4)),
				tx(1, 45, 50, rd("x", 1), rd("y", 4)),
			}},
			want: anomaly.GSingle,
		},
		{
			// The aborted version is still a version someone wrote: a read of
			// it is G1a, never Unwritten.
			name: "read of the aborted version",
			h: &anomaly.History{Txns: []anomaly.Txn{
				tx(9, 1, 1, wt("x", 1)),
				aborted(3, 5, wt("x", 2)),
				tx(1, 10, 20, rd("x", 2)),
				tx(2, 21, 30, rd("x", 1), wt("x", 3)),
			}},
			want: anomaly.G1a,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rep, err := anomaly.Check(c.h, anomaly.SnapshotIsolation)
			if err != nil {
				t.Fatalf("check: %v", err)
			}
			if !slices.ContainsFunc(rep.Violations, func(a anomaly.Anomaly) bool { return a.Type == c.want }) {
				t.Fatalf("want a %v violation, got:\n%s", c.want, rep)
			}
			for _, a := range rep.Violations {
				if a.Type == anomaly.Unwritten {
					t.Errorf("an aborted transaction's version was reported unwritten: %s", a)
				}
			}
		})
	}
}
