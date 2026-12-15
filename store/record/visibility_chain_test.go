package record_test

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// Version chains with several versions of one record at one (commit ts, cid)
// (task 3503 FINDING 5097, decision 5105): a statement that writes a record
// more than once links versions of equal (commit ts, cid), ordered by the
// (page sequence, offset) of their UPDATE undo records. A reader whose
// snapshot predates the statement walks the whole run; a chain whose run does
// not strictly descend in undo order is corrupt.

// sameStatementChain writes node 1's property "p" writes times in one
// statement of one transaction, after a committed version, while a reader
// snapshot taken before the transaction is pinned. Each value is out of line
// (an overflow chain): a version naming a chain is never coalesced (D570), so
// every write keeps its own UPDATE undo record at the statement's cid. It returns the pinned
// snapshot's view, the committed version's property block and the node id.
func sameStatementChain(ctx context.Context, t *testing.T, g *paged.Graph[int, float64], writes int) (old *paged.ReadView[int, float64], baseProps []byte, id uint64) {
	t.Helper()
	err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		var err error
		id, _, err = tx.CreateKeyedNode(ctx, 1, nil, nil)
		if err != nil {
			return err
		}
		tx.NextStatement()
		return tx.SetNodeProperty(ctx, id, "p", value.Int64Value(0))
	})
	if err != nil {
		t.Fatalf("base commit: %v", err)
	}
	baseProps = newestProps(ctx, t, g.Components(), id)
	s := g.BeginRead()
	t.Cleanup(func() { g.EndRead(s) })
	old = g.PagedView(s).(*paged.ReadView[int, float64])
	err = g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
		cid := tx.CID()
		for i := range writes {
			if err := tx.SetNodeProperty(ctx, id, "p", sameStatementValue(i+1)); err != nil {
				return err
			}
		}
		if tx.CID() != cid {
			t.Errorf("cid moved from %d to %d inside one statement", cid, tx.CID())
		}
		return nil
	})
	if err != nil {
		t.Fatalf("same-statement update: %v", err)
	}
	return old, baseProps, id
}

// sameStatementValue is an out-of-line string value depending on i.
func sameStatementValue(i int) value.PropertyValue {
	return value.StringValue(strconv.Itoa(i) + strings.Repeat("v", record.BigValueBytes))
}

// newestProps returns a copy of the property block of node id's newest
// version.
func newestProps(ctx context.Context, t *testing.T, c *paged.Components, id uint64) []byte {
	t.Helper()
	rec, err := c.Nodes.Read(ctx, id, new(record.NodeBuffer))
	if err != nil {
		t.Fatal(err)
	}
	body, err := rec.Parse(c.Nodes.EntryBytes())
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Clone(body.PropBlock())
}

// resolveNode resolves node id's newest version at snap with a deadline that
// turns an endless walk into a failure.
func resolveNode(t *testing.T, c *paged.Components, id uint64, snapView *paged.ReadView[int, float64]) (record.Version, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rec, err := c.Nodes.Read(ctx, id, new(record.NodeBuffer))
	if err != nil {
		t.Fatalf("read node %d: %v", id, err)
	}
	ver, err := c.Vis.Resolve(ctx, rec.Slot.Header, record.Target{Kind: undo.TargetNode, ID: id}, snapView.Snapshot(), new(record.VisBuffer))
	if errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("version chain walk did not end: %v", err)
	}
	return ver, err
}

// TestResolveSameStatementChain proves that a reader older than a statement
// that wrote one record several times resolves the version before the
// statement, within one undo page and across undo pages (where a later undo
// record has a smaller offset than an earlier one), and that the newest
// snapshot sees the newest version.
func TestResolveSameStatementChain(t *testing.T) {
	cases := []struct {
		name     string
		writes   int
		minPages int
	}{
		{"two-writes", 2, 1},
		{"three-writes", 3, 1},
		{"across-undo-pages", 300, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			g := openDense(t, denseModes[0])
			c := g.Components()
			old, baseProps, id := sameStatementChain(ctx, t, g, tc.writes)

			ver, err := resolveNode(t, c, id, old)
			if err != nil {
				t.Fatalf("resolve at the older snapshot: %v", err)
			}
			if !ver.Exists || !ver.Older {
				t.Fatalf("older snapshot: Exists %v Older %v, want an older existing version", ver.Exists, ver.Older)
			}
			if pages := runPages(ctx, t, c, id); pages < tc.minPages {
				t.Fatalf("the statement's undo records span %d page(s), want at least %d", pages, tc.minPages)
			}
			view, ok, err := c.Vis.Node(ctx, id, old.Snapshot(), new(record.VisBuffer))
			if err != nil || !ok {
				t.Fatalf("node at the older snapshot: %v, %v", ok, err)
			}
			body, err := view.Parse(c.Nodes.EntryBytes())
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(body.PropBlock(), baseProps) {
				t.Fatalf("older snapshot properties %x, want the base version's %x", body.PropBlock(), baseProps)
			}

			s := g.BeginRead()
			defer g.EndRead(s)
			ver, err = resolveNode(t, c, id, g.PagedView(s).(*paged.ReadView[int, float64]))
			if err != nil || !ver.Exists || ver.Older {
				t.Fatalf("newest snapshot: %+v, %v; want the newest version", ver, err)
			}
		})
	}
}

// runPages returns how many distinct undo pages hold the UPDATE records of
// node id's newest run of equal-cid versions.
func runPages(ctx context.Context, t *testing.T, c *paged.Components, id uint64) int {
	t.Helper()
	rec, err := c.Nodes.Read(ctx, id, new(record.NodeBuffer))
	if err != nil {
		t.Fatal(err)
	}
	var rb undo.ReadBuffer
	seqs := map[uint64]bool{}
	for h := rec.Slot.Header; !h.UndoPtr.IsNull(); {
		r, err := c.Undo.Read(ctx, h.UndoPtr, undo.Expect{}, &rb)
		if err != nil {
			t.Fatal(err)
		}
		seqs[r.PageSeq] = true
		next := record.HeaderFromWords(r.PrevHeader)
		if next.CID != h.CID || next.Stamp != h.Stamp {
			break
		}
		h = next
	}
	return len(seqs)
}

// TestResolveSameStatementChainCorrupt proves that a run of equal
// (commit ts, cid) versions whose undo records do not strictly descend in
// (page sequence, offset) is reported as ErrCorrupt, never walked forever:
// the middle version's predecessor pointer is redirected to its own undo
// record (a cycle) or to the newer undo record of the head.
func TestResolveSameStatementChainCorrupt(t *testing.T) {
	for _, target := range []string{"self", "newer"} {
		t.Run(target, func(t *testing.T) {
			ctx := context.Background()
			g := openDense(t, denseModes[0])
			c := g.Components()
			old, _, id := sameStatementChain(ctx, t, g, 3)

			rec, err := c.Nodes.Read(ctx, id, new(record.NodeBuffer))
			if err != nil {
				t.Fatal(err)
			}
			var rb undo.ReadBuffer
			head := rec.Slot.Header.UndoPtr // the third write's undo record
			r3, err := c.Undo.Read(ctx, head, undo.Expect{}, &rb)
			if err != nil {
				t.Fatal(err)
			}
			mid := record.HeaderFromWords(r3.PrevHeader).UndoPtr // the second write's undo record
			if mid.IsNull() {
				t.Fatal("second version has no undo record")
			}
			redirect := mid
			if target == "newer" {
				redirect = head
			}
			restore := patchPrevUndoPtr(ctx, t, c, mid, redirect)
			_, err = resolveNode(t, c, id, old)
			restore()
			if !errors.Is(err, record.ErrCorrupt) {
				t.Fatalf("corrupt chain: err = %v, want ErrCorrupt", err)
			}
			if _, err := resolveNode(t, c, id, old); err != nil {
				t.Fatalf("restored chain: %v", err)
			}
		})
	}
}

// updatePrevUndoWord is the word of an UPDATE undo record holding its
// prevHeader's undo pointer: frame, txid, cid/kind/key length, target id,
// then prevHeader (stamp, undoPtr, cid/flags/epoch) (format §13.3, §7.1).
const updatePrevUndoWord = 5

// patchPrevUndoPtr rewrites, in the page cache only, the prevHeader undo
// pointer of the UPDATE undo record at p to to. The frame stays pinned and is
// not marked dirty, so the change is never written; the returned function
// restores the word and unpins the frame.
func patchPrevUndoPtr(ctx context.Context, t *testing.T, c *paged.Components, p, to undo.Ptr) func() {
	t.Helper()
	kind := pagefile.FileKindUndo
	b := pagecache.MakeBinding(uint8(kind), p.Page())
	word := int(p.Offset())/8 + updatePrevUndoWord
	for {
		f, err := c.Pager.Fault(ctx, kind, p.Page())
		if err != nil {
			t.Fatal(err)
		}
		if !c.Frames.Pin(f) {
			t.Fatal("pin")
		}
		ok, err := c.Frames.ExclusiveAcquireBound(ctx, f, b)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			c.Frames.Unpin(f)
			continue
		}
		var w [1]uint64
		c.Arena.CopyWords(f, word, w[:])
		was := w[0]
		c.Arena.StoreWords(f, word, []uint64{uint64(to)})
		c.Frames.ExclusiveRelease(f)
		return func() {
			if err := c.Frames.ExclusiveAcquire(ctx, f); err != nil {
				t.Fatal(err)
			}
			c.Arena.StoreWords(f, word, []uint64{was})
			c.Frames.ExclusiveRelease(f)
			c.Frames.Unpin(f)
		}
	}
}

// TestResolveSameStatementWriters proves that engine writes of one statement
// that touch one node — a self-loop CreateRel on an existing node and on a
// node created in the same statement (written twice under one cid: INSERTED,
// then the loop), and DetachDeleteNode (relationship removals, then the delete
// stamp, under one cid) — leave chains an older snapshot reads: it sees the
// node's exact pre-statement body, or no node when it did not exist (task
// 3481 NOTE 5107). The self-loop on an existing node writes the node once (it
// also passes on the pre-fix code); it is kept as the contrast case.
func TestResolveSameStatementWriters(t *testing.T) {
	cases := []struct {
		name  string
		write func(ctx context.Context, tx *paged.Tx[int, float64], a uint64) (uint64, error)
		gone  bool // the node does not exist at a new snapshot
	}{
		{"self-loop CreateRel", func(ctx context.Context, tx *paged.Tx[int, float64], a uint64) (uint64, error) {
			_, err := tx.CreateRel(ctx, a, a, paged.DefaultRelType, 1, nil)
			return a, err
		}, false},
		{"new node and self-loop CreateRel", func(ctx context.Context, tx *paged.Tx[int, float64], _ uint64) (uint64, error) {
			n, _, err := tx.CreateKeyedNode(ctx, 3, nil, nil)
			if err != nil {
				return 0, err
			}
			_, err = tx.CreateRel(ctx, n, n, paged.DefaultRelType, 1, nil)
			return n, err
		}, false},
		{"DetachDeleteNode", func(ctx context.Context, tx *paged.Tx[int, float64], a uint64) (uint64, error) {
			return a, tx.DetachDeleteNode(ctx, a)
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			g := openDense(t, denseModes[0])
			c := g.Components()
			var a, b uint64
			err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
				var err error
				if a, _, err = tx.CreateKeyedNode(ctx, 1, []string{"L"}, nil); err != nil {
					return err
				}
				if b, _, err = tx.CreateKeyedNode(ctx, 2, nil, nil); err != nil {
					return err
				}
				tx.NextStatement()
				if _, err := tx.CreateRel(ctx, a, b, paged.DefaultRelType, 2, nil); err != nil {
					return err
				}
				tx.NextStatement()
				_, err = tx.CreateRel(ctx, b, a, paged.DefaultRelType, 3, nil)
				return err
			})
			if err != nil {
				t.Fatalf("base commit: %v", err)
			}
			rec, err := c.Nodes.Read(ctx, a, new(record.NodeBuffer))
			if err != nil {
				t.Fatal(err)
			}
			baseBody := bytes.Clone(rec.Body)
			s := g.BeginRead()
			defer g.EndRead(s)
			old := g.PagedView(s).(*paged.ReadView[int, float64])
			var id uint64
			if err := g.Update(ctx, func(tx *paged.Tx[int, float64]) error {
				var err error
				id, err = tc.write(ctx, tx, a)
				return err
			}); err != nil {
				t.Fatalf("same-statement write: %v", err)
			}
			view, ok, err := c.Vis.Node(ctx, id, old.Snapshot(), new(record.VisBuffer))
			switch {
			case err != nil:
				t.Fatalf("node at the older snapshot: %v", err)
			case id != a && ok:
				t.Fatal("a node created after the older snapshot exists in it")
			case id == a && (!ok || !bytes.Equal(view.Body, baseBody)):
				t.Fatalf("older snapshot: exists %v, want the pre-statement body %x", ok, baseBody)
			}
			s2 := g.BeginRead()
			defer g.EndRead(s2)
			_, ok, err = c.Vis.Node(ctx, id, g.PagedView(s2).(*paged.ReadView[int, float64]).Snapshot(), new(record.VisBuffer))
			if err != nil || ok == tc.gone {
				t.Fatalf("node at a new snapshot: exists %v, %v; want exists %v", ok, err, !tc.gone)
			}
		})
	}
}
