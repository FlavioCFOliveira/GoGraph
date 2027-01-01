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
	// Purge reads pages too: it ends before anything is counted.
	c := g.Components()
	for end := time.Now().Add(time.Minute); c.Purger.Stats().History != 0 || c.Undo.LiveUndoBytes() != 0; time.Sleep(time.Millisecond) {
		c.Purger.Notify()
		if time.Now().After(end) {
			t.Fatal("purge does not end")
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

// ahead returns the number of pages that were read before a fault asked for them. A fault of the
// purge of the store may count its page a moment before itself, so the number is exact to one.
func (h *hubGraph) ahead() int64 {
	s := h.g.Components().Pager.Stats()
	return int64(s.PagesRead) - int64(s.Faults)
}

func (h *hubGraph) pagesRead() int64 { return int64(h.g.Components().Pager.Stats().PagesRead) }

// Over a cache of a small part of the store, an expansion whose far nodes are read gives the same
// rows with and without read-ahead, and pages are read ahead for it, several with one read.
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
		before, pages := h.ahead(), h.pagesRead()
		want := mode.run()
		if n := h.ahead() - before; n > 1 {
			t.Errorf("%s: %d pages read ahead with the read-ahead off", mode.name, n)
		}
		without := h.pagesRead() - pages
		src.SwitchForTest(true, true)
		before, pages = h.ahead(), h.pagesRead()
		got := mode.run()
		if !slices.Equal(got, want) || (mode.rows != 0 && len(got) != mode.rows) {
			t.Errorf("%s: %d rows with read-ahead, %d without, want %d and the same", mode.name, len(got), len(want), mode.rows)
		}
		n, all := h.ahead()-before, h.pagesRead()-pages
		t.Logf("%s: %d pages read, %d of them ahead; %d without the read-ahead", mode.name, all, n, without)
		if n < all/2 {
			t.Errorf("%s: only %d of %d pages were read ahead", mode.name, n, all)
		}
		if all > without+without/8 {
			t.Errorf("%s: %d pages read, %d without the read-ahead: some were read in vain or twice", mode.name, all, without)
		}
	}
}

// Far nodes that are read at first and then no more, as those of another label once their label is
// known from its index, are not read ahead for long.
func TestPagedExpandStopsWhatIsNotRead_4228(t *testing.T) {
	testfw.Begin(t)
	h := newHubGraph(t, 2<<20, 6000)
	pages := int64(h.far / 11) // a node has more than a sixteenth of a page
	exp := h.expand(&treeRowsOp{rows: []Row{{expr.IntegerValue(int64(h.hub))}}})
	tested := 0
	exp.WithDstAdmit(func(id graph.NodeID) bool {
		tested++
		if tested <= 1000 {
			h.read(t, uint64(id))
		}
		return tested%100 == 0
	})
	if err := exp.Init(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := h.ahead()
	var row Row
	for {
		ok, err := exp.Next(&row)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
	}
	if err := exp.Close(); err != nil {
		t.Fatal(err)
	}
	if n := h.ahead() - before; tested != h.far || n < pages/20 || n > pages/2 {
		t.Errorf("%d of %d nodes tested, %d of about %d pages read ahead for the 1000 that were read", tested, h.far, n, pages)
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
		before := h.ahead()
		if d := run(); d != 0 {
			t.Errorf("%s: %+d rows", name, d)
		}
		if n := h.ahead() - before; n > 1 {
			t.Errorf("%s: %d pages read ahead", name, n)
		}
	}
}

// Nothing is read ahead in a store that fits in the cache.
func TestPagedExpandInMemoryReadsNothingAhead_4228(t *testing.T) {
	testfw.Begin(t)
	h := newHubGraph(t, 64<<20, 2000)
	before := h.ahead()
	if n := len(h.rows(t, 0, true)) + len(h.chunks(t, true, false)); n != 2*h.far {
		t.Fatalf("%d rows, want %d", n, 2*h.far)
	}
	if n := h.ahead() - before; n > 1 {
		t.Errorf("%d pages read ahead over a store that fits in the cache", n)
	}
}
