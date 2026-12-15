package cypher

// api_internal_extra_test.go — internal-package tests that target functions
// not reachable through the public Engine API at sufficient coverage:
// decodeTemporalString (all tag branches), buildUnwindOperator (nil-ListExpr
// fallback), and the walMutatorAdapter read-side helpers (HasEdge,
// DelEdgeProperty, OutDegree, ResolveNodeID, ResolveNodeLabel, WalkNodeIDs).
// These tests do not exercise WAL persistence — they only exercise the
// in-memory side of the adapter by attaching the adapter to a transient
// txn.Tx whose Begin / Rollback bookend the test.

import (
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/cypher/ir"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
)

// ─────────────────────────────────────────────────────────────────────────────
// lpg.UpgradeLegacyTagged — the legacy reader of the pre-rmp-#3186 tagged
// temporal strings: every tag branch (0x01 .. 0x06) plus the short-input and
// unknown-tag fallbacks, and the conversion lpgPropToExpr then applies.
// ─────────────────────────────────────────────────────────────────────────────

func TestUpgradeLegacyTagged_AllTagBranches(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want bool
	}{
		// 0x01 → date
		{"date_valid", "\x012024-05-21", true},
		{"date_malformed", "\x01not-a-date", false},

		// 0x02 → local date-time
		{"localdatetime_valid", "\x022024-05-21T13:45:00", true},
		{"localdatetime_malformed", "\x02garbage", false},

		// 0x03 → zoned date-time
		{"datetime_valid", "\x032024-05-21T13:45:00Z", true},
		{"datetime_malformed", "\x03oops", false},

		// 0x04 → local time
		{"localtime_valid", "\x0413:45:00", true},
		{"localtime_malformed", "\x04nope", false},

		// 0x05 → zoned time
		{"time_valid", "\x0513:45:00Z", true},
		{"time_malformed", "\x05bad", false},

		// 0x06 → duration
		{"duration_valid", "\x06P1D", true},
		{"duration_malformed", "\x06oops", false},

		// Negative / boundary
		{"empty_string", "", false},
		{"single_byte", "\x01", false},
		{"unknown_tag", "\x07anything", false},
		{"plain_string", "no tag here", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := lpg.UpgradeLegacyTagged(lpg.StringValue(tc.in))
			if got := up.Kind() == lpg.PropTemporal; got != tc.want {
				t.Fatalf("UpgradeLegacyTagged(%q): temporal=%v, want %v (value=%v)", tc.in, got, tc.want, up)
			}
			if !tc.want {
				if s, _ := up.String(); s != tc.in {
					t.Fatalf("an unconverted value changed: %q -> %q", tc.in, s)
				}
				return
			}
			if v := lpgPropToExpr(up); v.Kind() < expr.KindDate {
				t.Fatalf("converted %q reads back as %v (%T), want a temporal", tc.in, v, v)
			}
		})
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// buildUnwindOperator — nil ListExpr branch
// ─────────────────────────────────────────────────────────────────────────────

// TestBuildUnwindOperator_NilListExpr drives the early-return branch in
// buildUnwindOperator where the IR carries no parsed list expression: the
// produced Unwind operator must emit zero rows for every input row.
func TestBuildUnwindOperator_NilListExpr(t *testing.T) {
	t.Parallel()
	g := lpgtest.StringFloat64(t)
	if err := g.AddNode("A"); err != nil {
		t.Fatalf("AddNode: %v", err)
	}
	walker := &lpgNodeWalker{g: portAView(t, g)}

	// Build an Unwind IR node with a single-row Argument input and ListExpr=nil.
	// We use the public ir.NewUnwind constructor with the raw string variant
	// so ListExpr remains nil.
	u := &ir.Unwind{ElementVar: "x", ListExpression: "", ListExpr: nil}
	op, err := buildUnwindOperator(u, exec.NewArgument(), map[string]int{}, walker, nil, nil, nil)
	if err != nil {
		t.Fatalf("buildUnwindOperator: %v", err)
	}

	ctx := context.Background()
	if err := op.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	defer op.Close()

	var row exec.Row
	for {
		ok, err := op.Next(&row)
		if err != nil {
			t.Fatalf("Next: %v", err)
		}
		if !ok {
			break
		}
		t.Errorf("nil-ListExpr Unwind should emit no rows, got row=%v", row)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// irDirToExec — direction conversion smoke
// ─────────────────────────────────────────────────────────────────────────────

func TestIrDirToExec_AllDirections(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in   ir.Direction
		want exec.Direction
	}{
		{ir.DirectionOutgoing, exec.DirOut},
		{ir.DirectionIncoming, exec.DirIn},
		{ir.DirectionBoth, exec.DirBoth},
	}
	for _, c := range cases {
		if got := irDirToExec(c.in); got != c.want {
			t.Errorf("irDirToExec(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// lpgPropToExpr fallback to plain string for non-temporal SOH-leading values
// (covers the StringValue branch when decodeTemporalString returns false).
// ─────────────────────────────────────────────────────────────────────────────

func TestLpgPropToExpr_NonTemporalString(t *testing.T) {
	t.Parallel()

	pv := lpg.StringValue("hello world")
	v := lpgPropToExpr(pv)
	sv, ok := v.(expr.StringValue)
	if !ok {
		t.Fatalf("expected StringValue, got %T", v)
	}
	if string(sv) != "hello world" {
		t.Errorf("got %q, want %q", string(sv), "hello world")
	}
}
