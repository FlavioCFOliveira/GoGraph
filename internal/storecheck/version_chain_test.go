package storecheck

import (
	"fmt"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// chainVersions is more versions of one record than the constant that bounded
// the walk before rmp #4004 (4,096).
const chainVersions = 5000

// longChains builds, on b, a node and a relationship with chainVersions
// updates each that purge has not removed, and returns their ids. A
// transaction adds one version however often it writes a record, so each update
// is a transaction. Every version has a body of its own in props.bin: a body
// that no walk reaches is a leak.
func longChains(t *testing.T, env *testfw.Env, b *backend) (node, rel uint64) {
	t.Helper()
	ctx := t.Context()
	o := openStore(t, env, b, quiet, func(p *paged.Options) { p.UndoRetentionBytes = -1 })
	g := o.Paged()
	g.Components().Purger.Close()
	update(t, g, func(tx *paged.Tx[string, int64]) error {
		var err error
		if node, err = tx.CreateNode(ctx, []string{"L"}, nil); err != nil {
			return err
		}
		rel, err = tx.CreateRel(ctx, node, node, "R", 1, nil)
		return err
	})
	for i := range chainVersions {
		update(t, g, func(tx *paged.Tx[string, int64]) error {
			v := value.StringValue(fmt.Sprintf("%0200d", i))
			if err := tx.SetNodeProperty(ctx, node, "s", v); err != nil {
				return err
			}
			return tx.SetRelProperty(ctx, rel, "s", v)
		})
	}
	closeStore(t, o)
	return node, rel
}

// updateRecords returns the number of UPDATE records of target id in the live undo
// history of the store b holds.
func updateRecords(t *testing.T, c *checker, tk undo.TargetKind, id uint64) int {
	t.Helper()
	var n int
	for _, r := range c.s3.liveRec {
		if r.kind != undo.KindUpdate {
			continue
		}
		var p page
		if err := c.readPage(pagefile.FileKindUndo, r.ptr.Page(), &p); err != nil {
			t.Fatal(err)
		}
		if off := int(r.ptr.Offset()); undo.TargetKind(p[off+20]) == tk && getU64(&p, off+24) == id {
			n++
		}
	}
	return n
}

// TestLongVersionChains checks a store whose records have more versions than the
// walk was once allowed (rmp #4004).
func TestLongVersionChains(t *testing.T) {
	env := testfw.Begin(t)
	b := simBackend(t, env)
	node, rel := longChains(t, env, b)
	c := newChecker(t.Context(), b.input(), LevelCrossRef)
	defer c.close()
	if err := c.run(); err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct {
		tk undo.TargetKind
		id uint64
	}{{undo.TargetNode, node}, {undo.TargetRel, rel}} {
		if n := updateRecords(t, c, r.tk, r.id); n < chainVersions {
			t.Fatalf("target kind %d has %d versions in undo, want %d: the case proves nothing", r.tk, n, chainVersions)
		}
	}
	requireOK(t, c.rep)
}

// TestVersionChainCycle links the oldest versions of a node back to its head:
// the check must end and report it.
func TestVersionChainCycle(t *testing.T) {
	env := testfw.Begin(t)
	f := buildFixture(t, env, simBackend(t, env))
	c := inspect(t, f.b.input())
	var head *nodeRec
	for i := range c.s2.nodes {
		if c.s2.nodes[i].id == f.keyed[0] {
			head = &c.s2.nodes[i]
		}
	}
	if head == nil {
		t.Fatalf("no record of node %d", f.keyed[0])
	}
	h := head.slot.Header
	editPage(t, c, f.b, pagefile.FileKindUndo, h.UndoPtr.Page(), true, func(p *page) {
		off := int(h.UndoPtr.Offset()) + 32 // the header of the version it replaced
		if headerOf(p[off:]) == h {
			t.Fatal("the version already names itself")
		}
		for i, w := range h.Words() {
			putU64(p, off+8*i, w)
		}
	})
	rep := check(t, f.b.input(), LevelCrossRef)
	requireFinding(t, rep, KindMVCC, fileName(pagefile.FileKindNodes), head.page)
	if !strings.Contains(rep.String(), tooLong) {
		t.Fatalf("no finding names the cycle:\n%s", rep)
	}
}
