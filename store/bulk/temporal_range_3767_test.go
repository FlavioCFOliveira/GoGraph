package bulk_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/temporalbound"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// The openCypher year range as epoch fields: the days since 1970-01-01 of
// -999999999-01-01 and +999999999-12-31, and the seconds of the first and
// last instant of those days.
const (
	minDay3767 = -365243219162
	maxDay3767 = 365241780471
	minSec3767 = minDay3767 * 86400
	maxSec3767 = maxDay3767*86400 + 86399
)

// rangeInput3767 is a build input of two nodes keyed "a" and "b" and one
// relationship a->b; the property "t" is v on node "a" (onNode) or on the
// relationship.
func rangeInput3767(t *testing.T, v lpg.PropertyValue, onNode bool) *bulk.Input {
	t.Helper()
	codec := txn.NewStringCodec()
	var nodeProps, relProps []bulk.Property
	if onNode {
		nodeProps = []bulk.Property{{Key: "t", Value: v}}
	} else {
		relProps = []bulk.Property{{Key: "t", Value: v}}
	}
	return &bulk.Input{
		Nodes: func(yield func(*bulk.Node, error) bool) {
			for i, k := range []string{"a", "b"} {
				key, err := codec.Encode(nil, k)
				if err != nil {
					yield(nil, err)
					return
				}
				n := &bulk.Node{Key: key}
				if i == 0 {
					n.Props = nodeProps
				}
				if !yield(n, nil) {
					return
				}
			}
		},
		Rels: func(yield func(*bulk.Rel, error) bool) {
			yield(&bulk.Rel{Type: "R", Src: 1, Dst: 2, Props: relProps}, nil)
		},
	}
}

// TestBuildTemporalYearRange_3767: Build refuses a node or relationship
// property holding a Date, LocalDateTime or DateTime one step beyond the
// openCypher year range — also inside a list — with an error wrapping both
// bulk.ErrInvalidInput and lpg.ErrInvalidTemporal, and leaves the target as it
// found it; it builds both ends of the range; and under
// temporalbound.KeepStored (a migration copying an existing store) it builds
// the out-of-range value, which reads back exactly.
func TestBuildTemporalYearRange_3767(t *testing.T) {
	env := testfw.Begin(t)
	const off = 5 * 3600
	tv := lpg.TemporalValue
	in := []lpg.PropertyValue{
		tv(lpg.Temporal{Kind: lpg.TemporalDate, Days: minDay3767}),
		tv(lpg.Temporal{Kind: lpg.TemporalLocalDateTime, Seconds: maxSec3767, Nanos: 999_999_999}),
		tv(lpg.Temporal{Kind: lpg.TemporalDateTime, Seconds: maxSec3767 + off, Offset: -off}),
	}
	outT := []lpg.Temporal{
		{Kind: lpg.TemporalDate, Days: maxDay3767 + 1},
		{Kind: lpg.TemporalLocalDateTime, Seconds: minSec3767 - 1},
		{Kind: lpg.TemporalDateTime, Seconds: minSec3767 - off - 1, Offset: off},
	}
	out := make([]lpg.PropertyValue, 0, 2*len(outT))
	for _, o := range outT {
		out = append(out, tv(o), lpg.ListValue([]lpg.PropertyValue{lpg.Int64Value(1), tv(o)}))
	}
	enc := weightEncoding(t, weightless)
	root := env.TempDir()
	n := 0
	build := func(name string, v lpg.PropertyValue, onNode, keep bool) (string, error) {
		n++
		dir := filepath.Join(root, fmt.Sprintf("%s-%d", name, n))
		ctx := t.Context()
		if keep {
			ctx = temporalbound.KeepStored(ctx)
		}
		_, err := bulk.Build(ctx, dir, rangeInput3767(t, v, onNode), bulk.BuildOptions{Codecs: stringKeys, Weight: enc})
		return dir, err
	}
	readBack := func(dir string, want lpg.PropertyValue, onNode bool) {
		t.Helper()
		o := mustOpen(t, dir, weightless)
		g := o.Graph()
		var got lpg.PropertyValue
		var ok bool
		if onNode {
			got, ok = g.GetNodeProperty("a", "t")
		} else {
			got, ok = g.GetEdgeProperty("a", "b", "t")
		}
		mustClose(t, o)
		if !ok || renderValue(t, got) != renderValue(t, want) {
			t.Fatalf("%s reads back %s (%v); built %s", dir, renderValue(t, got), ok, renderValue(t, want))
		}
	}
	for _, onNode := range []bool{true, false} {
		for _, v := range in {
			dir, err := build("in", v, onNode, false)
			if err != nil {
				t.Fatalf("Build of in-range %s (node %v): %v", renderValue(t, v), onNode, err)
			}
			readBack(dir, v, onNode)
		}
		for _, v := range out {
			dir, err := build("out", v, onNode, false)
			if !errors.Is(err, bulk.ErrInvalidInput) || !errors.Is(err, lpg.ErrInvalidTemporal) {
				t.Fatalf("Build of %s (node %v) = %v; want an error wrapping bulk.ErrInvalidInput and lpg.ErrInvalidTemporal", renderValue(t, v), onNode, err)
			}
			if _, serr := os.Stat(dir); !errors.Is(serr, os.ErrNotExist) {
				t.Fatalf("refused build left %s (%v)", dir, serr)
			}
			kept, err := build("kept", v, onNode, true)
			if err != nil {
				t.Fatalf("Build of %s (node %v) under KeepStored: %v", renderValue(t, v), onNode, err)
			}
			readBack(kept, v, onNode)
		}
	}
}
