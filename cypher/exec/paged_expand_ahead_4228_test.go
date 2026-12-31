package exec

// paged_expand_ahead_4228_test.go — the read-ahead of the far nodes of an expansion (rmp #4228).

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// hubGraph is a node of label Hub with a relationship from each of many wide nodes.
type hubGraph struct {
	g   *paged.Graph[string, float64]
	ps  PagedSource
	hub uint64
	far int
}

func newHubGraph(t *testing.T, cacheBytes int64, far int) *hubGraph {
	t.Helper()
	ctx := t.Context()
	g, err := paged.OpenInMemory(ctx, paged.Config[string, float64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(),
	}, &paged.Options{PageCacheBytes: cacheBytes})
	if err != nil {
		t.Fatal(err)
	}
	h := &hubGraph{g: g, far: far}
	// The body of each far node is long and holds its values: one longer value would lie in a
	// chain of its own, and the slots of all nodes, with their short bodies, fit in the cache.
	pad := make([]paged.Property, 10)
	for i := range pad {
		pad[i] = paged.Property{Key: fmt.Sprintf("pad%d", i), Value: value.StringValue(strings.Repeat("x", 120))}
	}
	if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		var err error
		h.hub, err = tx.CreateNode(ctx, []string{"Hub"}, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for from := 0; from < far; from += 1000 {
		if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			for range min(1000, far-from) {
				id, err := tx.CreateNode(ctx, []string{"Far"}, pad)
				if err != nil {
					return err
				}
				if _, err := tx.CreateRel(ctx, id, h.hub, "R", 1, nil); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	snap := g.BeginRead()
	t.Cleanup(func() {
		g.EndRead(snap)
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := g.Close(ctx); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	var ok bool
	if h.ps, ok = g.PagedView(snap).(PagedSource); !ok {
		t.Fatal("the paged view does not implement PagedSource")
	}
	return h
}

// read reads the properties of a far node, as an operator above the expansion does.
func (h *hubGraph) read(t *testing.T, id uint64) {
	t.Helper()
	pc := h.ps.PagedKernel().PropertyCursor()
	defer pc.Close()
	if ok, err := pc.InitNode(t.Context(), h.ps.PagedSnapshot(), id); err != nil || !ok {
		t.Fatalf("node %d: %t, %v", id, ok, err)
	}
}

func (h *hubGraph) expand(input Operator) *PagedExpand {
	return NewPagedExpand(input, h.ps, PagedExpandConfig{Types: []string{"R"}, Direction: DirIn})
}

// rows runs the expansion by rows and returns "rel dst" of at most limit of them (0: all).
func (h *hubGraph) rows(t *testing.T, limit int, read bool) []string {
	t.Helper()
	op := h.expand(&treeRowsOp{rows: []Row{{expr.IntegerValue(int64(h.hub))}}})
	if err := op.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var out []string
	var row Row
	for limit == 0 || len(out) < limit {
		ok, err := op.Next(&row)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		if read {
			dst, _ := row[3].(expr.IntegerValue)
			h.read(t, uint64(dst))
		}
		out = append(out, fmt.Sprint(row[2], " ", row[3]))
	}
	if err := op.Close(); err != nil {
		t.Fatal(err)
	}
	return out
}

// chunks is rows by chunks; admit reads the far nodes inside the expansion.
func (h *hubGraph) chunks(t *testing.T, read, admit bool) []string {
	t.Helper()
	exp := h.expand(NewPagedLabelScan(h.ps, []string{"Hub"}))
	if admit {
		exp.WithDstAdmit(func(id graph.NodeID) bool { h.read(t, uint64(id)); return id%7 != 0 })
	}
	op, ok := NewColumnarPagedExpand(exp)
	if !ok {
		t.Fatal("no columnar form")
	}
	if err := op.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	var out []string
	c := op.NewOutputChunk(DefaultChunkCapacity)
	for {
		c.Reset()
		n, err := op.FillChunk(c, DefaultChunkCapacity)
		if err != nil {
			t.Fatal(err)
		}
		for r := range n {
			rel, _ := c.Int64(2, r)
			dst, _ := c.Int64(3, r)
			if read {
				h.read(t, uint64(dst))
			}
			out = append(out, fmt.Sprint(rel, " ", dst))
		}
		if !c.TakePartial() && n < DefaultChunkCapacity {
			break // the contract of [ChunkProducer]: this is the end
		}
	}
	if err := op.Close(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (h *hubGraph) hints() uint64 {
	s := h.g.Components().Prefetch.Stats()
	return s.Requests + s.DroppedQueueFull
}

// Over a cache of a small part of the store, an expansion whose far nodes are read gives the same
// rows with and without read-ahead, and the prefetcher reads pages for it.
func TestPagedExpandReadsAhead_4228(t *testing.T) {
	testfw.Begin(t)
	h := newHubGraph(t, 2<<20, 6000)
	src := kernelAhead(h.ps.PagedKernel())
	if !src.Crowded() {
		t.Fatal("the store fits in the cache: the test proves nothing")
	}
	for _, mode := range []struct {
		name string
		run  func() []string
		rows int
	}{
		{"rows", func() []string { return h.rows(t, 0, true) }, h.far},
		{"chunks", func() []string { return h.chunks(t, true, false) }, h.far},
		{"chunks, read inside", func() []string { return h.chunks(t, false, true) }, 0},
	} {
		src.SwitchForTest(true, false)
		before := h.hints()
		want := mode.run()
		if n := h.hints() - before; n != 0 {
			t.Errorf("%s: %d hints with the read-ahead off", mode.name, n)
		}
		src.SwitchForTest(true, true)
		pages := h.g.Components().Prefetch.Stats().Pages
		got := mode.run()
		if !slices.Equal(got, want) || (mode.rows != 0 && len(got) != mode.rows) {
			t.Errorf("%s: %d rows with read-ahead, %d without, want %d and the same", mode.name, len(got), len(want), mode.rows)
		}
		if h.g.Components().Prefetch.Stats().Pages == pages {
			t.Errorf("%s: no page was read ahead", mode.name)
		}
	}
}

// Nothing is read ahead for a LIMIT of one row, or for far nodes that nobody reads.
func TestPagedExpandReadsAheadOnlyWhatIsRead_4228(t *testing.T) {
	testfw.Begin(t)
	h := newHubGraph(t, 2<<20, 6000)
	for name, run := range map[string]func() int{
		"one row":        func() int { return len(h.rows(t, 1, true)) - 1 },
		"rows, unread":   func() int { return len(h.rows(t, 0, false)) - h.far },
		"chunks, unread": func() int { return len(h.chunks(t, false, false)) - h.far },
	} {
		before := h.hints()
		if d := run(); d != 0 {
			t.Errorf("%s: %+d rows", name, d)
		}
		if n := h.hints() - before; n != 0 {
			t.Errorf("%s: %d hints", name, n)
		}
	}
}

// A store that fits in the cache gets no hint.
func TestPagedExpandInMemoryHintsNothing_4228(t *testing.T) {
	testfw.Begin(t)
	h := newHubGraph(t, 64<<20, 2000)
	if n := len(h.rows(t, 0, true)) + len(h.chunks(t, true, false)); n != 2*h.far {
		t.Fatalf("%d rows, want %d", n, 2*h.far)
	}
	if n := h.hints(); n != 0 {
		t.Errorf("%d hints over a store that fits in the cache", n)
	}
}
