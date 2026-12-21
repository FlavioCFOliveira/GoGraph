package model

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestRegen_PureFunction checks the expectation's algebra on random nodes and
// versions: version 1 writes every node, the value changes exactly at the
// versions that write the node, and the last write never exceeds the version.
func TestRegen_PureFunction(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	rg := NewRegen(r.Uint64())
	again := NewRegen(rg.seed)
	for range testfw.AtLeast(r, 2000) {
		i, v := r.Uint64N(1<<40), 2+r.Uint64N(1000)
		if p := rg.Period(i); p < 1 || p > regenMaxPeriod {
			t.Fatalf("Period(%d) = %d, outside [1, %d]", i, p, regenMaxPeriod)
		}
		if !rg.Written(i, 1) || rg.LastWrite(i, 1) != 1 {
			t.Fatalf("node %d: version 1 must write it", i)
		}
		if lw := rg.LastWrite(i, v); lw > v || !rg.Written(i, lw) {
			t.Fatalf("node %d version %d: LastWrite %d is not a writing version at or before it", i, v, lw)
		}
		if changed := rg.Value(i, v) != rg.Value(i, v-1); changed != rg.Written(i, v) {
			t.Fatalf("node %d version %d: value changed=%v, written=%v", i, v, changed, rg.Written(i, v))
		}
		if rg.Value(i, v) != again.Value(i, v) {
			t.Fatalf("node %d version %d: Value is not a pure function of the seed", i, v)
		}
	}
}

// TestRegen_VerifiesStore writes versions 1 to 4 of a regenerated store to an
// in-memory paged graph, verifies each at a fresh snapshot and version 2 at a
// snapshot held across the later writes, and requires verification to fail
// for a wrong version, node count or seed.
func TestRegen_VerifiesStore(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := t.Context()
	g := openEngine(t, env)
	n := uint64(testfw.AtLeast(r, 2000))
	rg := NewRegen(r.Uint64())
	const versions = 4
	var held = g.BeginRead() // version 0 until replaced below
	defer func() { g.EndRead(held) }()
	for v := uint64(1); v <= versions; v++ {
		if err := ApplyRegen(ctx, g, rg, n, v); err != nil {
			t.Fatal(err)
		}
		snap := g.BeginRead()
		err := VerifyRegen(ctx, g, snap, rg, n, v)
		if v == 2 {
			g.EndRead(held)
			held = snap
		} else {
			g.EndRead(snap)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := VerifyRegen(ctx, g, held, rg, n, 2); err != nil {
		t.Fatalf("snapshot of version 2 after version %d: %v", versions, err)
	}
	cases := []struct {
		name string
		rg   Regen
		n, v uint64
	}{
		{"stale version", rg, n, 3},
		{"future version", rg, n, versions + 1},
		{"node count", rg, n + 1, 2},
		{"seed", NewRegen(rg.seed + 1), n, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			if err := VerifyRegen(ctx, g, held, tc.rg, tc.n, tc.v); err == nil {
				t.Fatalf("VerifyRegen(version %d, %d nodes) of the version-2 snapshot passed", tc.v, tc.n)
			} else {
				t.Logf("detected: %v", err)
			}
		})
	}
}
