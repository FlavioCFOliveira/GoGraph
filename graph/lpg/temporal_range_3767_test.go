package lpg_test

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/internal/temporalbound"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/engcfg"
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

// yearRangeValues3767 returns temporals at both ends of the openCypher year
// range (in) and one step beyond each end (out), for Date, LocalDateTime and
// DateTime; the DateTime pairs straddle the range on the wall clock at a
// non-zero offset. Each out value is also returned inside a list.
func yearRangeValues3767() (in, out []lpg.PropertyValue) {
	const off = 5 * 3600
	tv := lpg.TemporalValue
	inT := []lpg.Temporal{
		{Kind: lpg.TemporalDate, Days: minDay3767},
		{Kind: lpg.TemporalDate, Days: maxDay3767},
		{Kind: lpg.TemporalLocalDateTime, Seconds: minSec3767},
		{Kind: lpg.TemporalLocalDateTime, Seconds: maxSec3767, Nanos: 999_999_999},
		{Kind: lpg.TemporalDateTime, Seconds: minSec3767 - off, Offset: off},
		{Kind: lpg.TemporalDateTime, Seconds: maxSec3767 + off, Offset: -off, Zone: "Etc/GMT+5"},
	}
	outT := []lpg.Temporal{
		{Kind: lpg.TemporalDate, Days: minDay3767 - 1},
		{Kind: lpg.TemporalDate, Days: maxDay3767 + 1},
		{Kind: lpg.TemporalLocalDateTime, Seconds: minSec3767 - 1},
		{Kind: lpg.TemporalLocalDateTime, Seconds: maxSec3767 + 1},
		{Kind: lpg.TemporalDateTime, Seconds: minSec3767 - off - 1, Offset: off},
		{Kind: lpg.TemporalDateTime, Seconds: maxSec3767 + off + 1, Offset: -off},
	}
	for _, t := range inT {
		in = append(in, tv(t))
	}
	for _, t := range outT {
		out = append(out, tv(t), lpg.ListValue([]lpg.PropertyValue{lpg.Int64Value(1), tv(t)}))
	}
	return in, out
}

// openRange3767 opens an in-memory paged engine and an lpg.Graph over it; the
// graph, which closes the engine, is closed when the test ends.
func openRange3767(t *testing.T, env *testfw.Env) (*lpg.Graph[int64, float64], *paged.Graph[int64, float64]) {
	t.Helper()
	opts, _ := engcfg.New(t, env).Paged()
	pg, err := paged.OpenInMemory[int64, float64](t.Context(), paged.Config[int64, float64]{
		Codec: codec.Int64(), WeightCodec: codec.Float64Weight(),
	}, &opts)
	if err != nil {
		t.Fatalf("paged.OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), conformCloseTimeout)
		defer cancel()
		if err := pg.Close(ctx); err != nil {
			t.Errorf("paged.Graph.Close: %v", err)
		}
	})
	g, err := lpg.NewWithBackend[int64, float64](pg)
	if err != nil {
		t.Fatalf("lpg.NewWithBackend: %v", err)
	}
	lpgtest.Own(t, g)
	return g, pg
}

// TestPropertyWriteTemporalYearRange_3767: every public property write refuses
// a Date, LocalDateTime or DateTime whose year lies outside
// -999999999..+999999999 — also as a list element — with an error wrapping
// lpg.ErrInvalidTemporal and writes nothing; both ends of the range are stored
// and read back unchanged.
func TestPropertyWriteTemporalYearRange_3767(t *testing.T) {
	env := testfw.Begin(t)
	g, pg := openRange3767(t, env)
	ctx := t.Context()
	in, out := yearRangeValues3767()
	const key = "t"
	if err := g.AddEdge(1, 2, 1); err != nil {
		t.Fatalf("AddEdge: %v", err)
	}
	h, err := g.AddEdgeH(3, 4, 1)
	if err != nil {
		t.Fatalf("AddEdgeH: %v", err)
	}
	var nodeID, relID uint64
	if err := pg.Update(ctx, func(tx *paged.Tx[int64, float64]) error {
		var err error
		if nodeID, err = tx.CreateNode(ctx, nil, nil); err != nil {
			return err
		}
		relID, err = tx.CreateRel(ctx, nodeID, nodeID, "R", 1, nil)
		return err
	}); err != nil {
		t.Fatalf("seed relationship: %v", err)
	}

	type setter struct {
		name string
		set  func(v lpg.PropertyValue) error
		// get reads the property back; nil when the setter creates a fresh
		// entity per call, whose refusal is checked by the commit count.
		get func() (lpg.PropertyValue, bool)
	}
	props := func(v lpg.PropertyValue) []paged.Property { return []paged.Property{{Key: key, Value: v}} }
	nextKey := int64(1000)
	setters := []setter{
		{"Graph.SetNodeProperty", func(v lpg.PropertyValue) error { return g.SetNodeProperty(10, key, v) },
			func() (lpg.PropertyValue, bool) { return g.GetNodeProperty(10, key) }},
		{"Graph.SetEdgeProperty", func(v lpg.PropertyValue) error { return g.SetEdgeProperty(1, 2, key, v) },
			func() (lpg.PropertyValue, bool) { return g.GetEdgeProperty(1, 2, key) }},
		{"Graph.SetEdgePropertyByHandle", func(v lpg.PropertyValue) error { return g.SetEdgePropertyByHandle(3, 4, h, key, v) },
			func() (lpg.PropertyValue, bool) { return g.EdgePropertyByHandle(3, 4, h, key) }},
		{"Graph.AddEdgeLabeledWithProperty", func(v lpg.PropertyValue) error {
			return g.AddEdgeLabeledWithProperty(20, 21, 1, "R", key, v)
		}, nil}, // each call adds a parallel edge
		{"Tx.SetNodeProperty", func(v lpg.PropertyValue) error {
			return pg.Update(ctx, func(tx *paged.Tx[int64, float64]) error {
				id, _, err := tx.CreateKeyedNode(ctx, 30, nil, nil)
				if err != nil {
					return err
				}
				return tx.SetNodeProperty(ctx, id, key, v)
			})
		}, func() (lpg.PropertyValue, bool) { return g.GetNodeProperty(30, key) }},
		{"Tx.SetRelProperty", func(v lpg.PropertyValue) error {
			return pg.Update(ctx, func(tx *paged.Tx[int64, float64]) error { return tx.SetRelProperty(ctx, relID, key, v) })
		}, nil},
		{"Tx.CreateNode", func(v lpg.PropertyValue) error {
			return pg.Update(ctx, func(tx *paged.Tx[int64, float64]) error {
				_, err := tx.CreateNode(ctx, nil, props(v))
				return err
			})
		}, nil},
		{"Tx.CreateKeyedNode", func(v lpg.PropertyValue) error {
			nextKey++
			return pg.Update(ctx, func(tx *paged.Tx[int64, float64]) error {
				_, _, err := tx.CreateKeyedNode(ctx, nextKey, nil, props(v))
				return err
			})
		}, nil},
		{"Tx.CreateRel", func(v lpg.PropertyValue) error {
			return pg.Update(ctx, func(tx *paged.Tx[int64, float64]) error {
				_, err := tx.CreateRel(ctx, nodeID, nodeID, "R", 1, props(v))
				return err
			})
		}, nil},
	}
	for _, s := range setters {
		for _, v := range in {
			if err := s.set(v); err != nil {
				t.Fatalf("%s(%v) refused an in-range value: %v", s.name, v, err)
			}
			if s.get != nil {
				if got, ok := s.get(); !ok || !sameTemporal3767(got, v) {
					t.Fatalf("%s(%v) read back %v, %v", s.name, v, got, ok)
				}
			}
		}
		before := pg.WriteCounts()
		for _, v := range out {
			err := s.set(v)
			if !errors.Is(err, lpg.ErrInvalidTemporal) {
				t.Fatalf("%s(%v) = %v; want an error wrapping lpg.ErrInvalidTemporal", s.name, v, err)
			}
			if s.get != nil {
				if got, ok := s.get(); !ok || !sameTemporal3767(got, in[len(in)-1]) {
					t.Fatalf("%s(%v) was refused but the property now reads %v, %v", s.name, v, got, ok)
				}
			}
		}
		if after := pg.WriteCounts(); after.Commits != before.Commits {
			t.Fatalf("%s: refused writes committed %d transactions", s.name, after.Commits-before.Commits)
		}
	}

	// A migration copies an existing store under temporalbound.KeepStored:
	// the transactional writes accept every out-of-range value and it reads
	// back exactly.
	keep := temporalbound.KeepStored(ctx)
	for i, v := range out {
		k := int64(5000 + i)
		if err := pg.Update(keep, func(tx *paged.Tx[int64, float64]) error {
			id, _, err := tx.CreateKeyedNode(keep, k, nil, props(v))
			if err != nil {
				return err
			}
			if err := tx.SetNodeProperty(keep, id, "u", v); err != nil {
				return err
			}
			return tx.SetRelProperty(keep, relID, key, v)
		}); err != nil {
			t.Fatalf("write of %v under KeepStored: %v", v, err)
		}
		for _, pk := range []string{key, "u"} {
			got, ok := g.GetNodeProperty(k, pk)
			if !ok || model3767(got) != model3767(v) {
				t.Fatalf("kept %v reads back %v, %v", v, got, ok)
			}
		}
	}
}

// model3767 renders a temporal, or a list of int64 and temporals, for
// comparison.
func model3767(v lpg.PropertyValue) string {
	if l, ok := v.List(); ok {
		s := "["
		for _, e := range l {
			s += model3767(e) + ","
		}
		return s + "]"
	}
	if tv, ok := v.Temporal(); ok {
		txt, _ := tv.MarshalText()
		return string(txt)
	}
	i, _ := v.Int64()
	return strconv.FormatInt(i, 10)
}

// sameTemporal3767 reports whether a and b both carry the same temporal.
func sameTemporal3767(a, b lpg.PropertyValue) bool {
	ta, okA := a.Temporal()
	tb, okB := b.Temporal()
	return okA && okB && ta == tb
}
