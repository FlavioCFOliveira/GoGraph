package undo_test

// purge_again_4111_test.go — a purged transaction is not walked again after an open, through
// undo pages that belong to others by then (rmp #4111).
//
// A transaction T ends at the very end of a full undo page. Purge finishes it, but the head of
// its stream cannot move. Later transactions of other streams write the same node; purge has
// nothing to free there, so their links to T stay; their undo pages are freed and used again.
// The store is then crashed or closed at each point between the purge of T and the reuse, and
// opened again. The store runs on a [simdisk.Disk]. A store of the code before #4111 is made
// by the seam that leaves out the record that says that T is purged.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/check"
	"github.com/FlavioCFOliveira/GoGraph/store/pagecache"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// paNode is what the model holds of a node.
type paNode struct {
	p, q   string
	labels []string // sorted
}

// paStore is a store with a model of its committed content.
type paStore struct {
	t      *testing.T
	d      *simdisk.Disk
	g      *ffGraph
	model  map[uint64]paNode
	legacy atomic.Bool // the store is written by the code before #4111
	// step, when set, is called when an advance is deferred, before and after the record.
	step     atomic.Pointer[func(marked bool)]
	repeated uint64 // transactions that an open found purged and not marked
	spare    int    // bytes that exact leaves free
	last     uint64 // the transaction id of the last T
	held     uint64 // the transaction that keeps stream 0 from writers, 0 for none
}

func paNew(t *testing.T, seed uint64) *paStore {
	t.Helper()
	s := &paStore{t: t, d: ffNewStore(t, seed), model: map[uint64]paNode{}}
	s.open(nil)
	return s
}

// open opens the store; hold, when set, configures the purge before it starts.
func (s *paStore) open(hold func(p *undo.Purger)) {
	s.t.Helper()
	s.held = 0
	s.g, _ = ffOpen(s.t, s.d, func(p *undo.Purger) {
		undo.SetPurgeDeferStep(p, func(marked bool) bool {
			if f := s.step.Load(); f != nil {
				(*f)(marked)
			}
			return !s.legacy.Load()
		})
		if hold != nil {
			hold(p)
		}
	})
}

func (s *paStore) update(f func(tx *paged.Tx[string, float64]) error) {
	s.t.Helper()
	if err := s.g.Update(s.t.Context(), f); err != nil {
		s.t.Fatalf("write: %v", err)
	}
}

func (s *paStore) create(n paNode) (id uint64) {
	s.t.Helper()
	s.update(func(tx *paged.Tx[string, float64]) (err error) {
		id, err = tx.CreateNode(s.t.Context(), n.labels, []paged.Property{{Key: "p", Value: lpg.StringValue(n.p)}, {Key: "q", Value: lpg.StringValue(n.q)}})
		return err
	})
	if _, ok := s.model[id]; ok {
		s.t.Fatalf("node id %d was given out twice", id)
	}
	s.model[id] = n
	return id
}

func paText(c byte, n int) string { return strings.Repeat(string(c), n) }

// tail returns the tail page of stream st and its free offset.
func (s *paStore) tail(st int) (e undo.DirEntry, seq uint64, lower int, img [pagefile.PageSize / 8]uint64) {
	s.t.Helper()
	read := func(page uint64) {
		if err := s.g.Components().Pager.ReadPage(s.t.Context(), pagefile.FileKindUndo, page, &img); err != nil {
			s.t.Fatalf("read undo page %d: %v", page, err)
		}
	}
	page, off := undo.DirLocation(st)
	read(page)
	e, err := undo.DecodeDirEntry([4]uint64(img[off/8:off/8+4]), page)
	if err != nil {
		s.t.Fatal(err)
	}
	if e.TailPage == 0 {
		return e, 0, 0, img
	}
	read(e.TailPage)
	hdr := [8]uint64(img[:8])
	pi := undo.DecodePageInfo(&hdr)
	return e, pi.Seq, int(pi.Header.Lower), img
}

const (
	paMin, paMax = 200, 1000 // lengths of the padding value: rewritten where it is
)

// errAgain asks for another try with more room in the page.
var errAgain = errors.New("the page has no room for the exact end")

// exact runs f in a transaction on stream 0 and lets its undo end at the very end of the
// pages-th page after the one it begins in, by rewriting q of node pad. With abort it rolls back.
// With top it begins at the first position of a page; otherwise, with pages 0, it lies in one
// page together with the end of the transaction before it.
func (s *paStore) exact(pad uint64, pages int, top, abort bool, f func(tx *paged.Tx[string, float64]) error) {
	s.t.Helper()
	ctx := s.t.Context()
	errAbort := errors.New("roll back")
	for try := 0; ; try++ {
		if top {
			s.lead(pad)
		}
		n := s.model[pad]
		_, before, _, _ := s.tail(0)
		err := s.g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			if err := f(tx); err != nil {
				return err
			}
			s.last = tx.TxID()
			writes := 0
			set := func(l int) error {
				tx.NextStatement()
				writes++
				n.q = paText(byte('0'+writes%10), l)
				return tx.SetNodeProperty(ctx, pad, "q", lpg.StringValue(n.q))
			}
			if st := mvcc.TxIDStream(tx.TxID()); st != 0 {
				return fmt.Errorf("stream %d, want 0", st)
			}
			// The undo of a value written where the old one is holds the old one, and its size is
			// known. That of a value that moves is another one. A value of the same length stays;
			// what one of another length does is taken from the last change.
			for range 2 {
				if err := set(paMin); err != nil {
					return err
				}
			}
			_, first, l0, _ := s.tail(0)
			if err := set(paMin); err != nil {
				return err
			}
			_, seq, l1, _ := s.tail(0)
			if seq != first || !top && pages == 0 && first != before {
				return errAgain
			}
			same := func(l int) int { return l1 - l0 + l - paMin }
			moved := 0 // the size of the undo of a move, 0 while the value stays
			last := first + uint64(pages)
			for {
				_, seq, lower, _ := s.tail(0)
				left := pagefile.PageSize - s.spare - lower
				if seq == last && left == 0 {
					if abort {
						return errAbort
					}
					return nil
				}
				l := 600 + 16*try // another way to the end in each try
				change := moved
				if change == 0 {
					change = same(len(n.q))
				}
				if rest := left - change - same(0); seq == last && left == same(len(n.q)) {
					l = len(n.q)
				} else if seq == last && rest <= paMax {
					l = rest
				}
				if seq > last || l < paMin {
					return errAgain
				}
				old := len(n.q)
				if err := set(l); err != nil {
					return err
				}
				if _, now, to, _ := s.tail(0); l != old && now == seq {
					if moved = to - lower; moved == same(old) {
						moved = 0
					}
				}
			}
		})
		switch {
		case err == nil:
			s.model[pad] = n
			return
		case abort && errors.Is(err, errAbort):
			return
		case errors.Is(err, errAgain) && try < 20: // from another place in a page
		default:
			s.t.Fatalf("transaction with an exact end: %v", err)
		}
	}
}

// awaitDeferred waits until purge has finished the transaction at the head of stream 0, which
// ends at the end of a full page.
func (s *paStore) awaitDeferred() {
	s.t.Helper()
	before := s.g.Components().Purger.Stats().Deferred
	s.g.Components().Purger.Notify()
	dfAwait(s.t, s.g, "the deferred head advance", func() bool {
		st := s.g.Components().Purger.Stats()
		return st.Deferred > before && st.History == 0
	})
}

// hold keeps stream 0 from every writer, so that the deferred advance stays deferred.
func (s *paStore) hold() {
	s.t.Helper()
	txid, _, err := s.g.Components().Status.Begin(s.t.Context(), 0)
	if err != nil {
		s.t.Fatal(err)
	}
	if st := mvcc.TxIDStream(txid); st != 0 {
		s.t.Fatalf("held stream %d, want 0", st)
	}
	s.held = txid
}

func (s *paStore) release() {
	s.t.Helper()
	if s.held == 0 {
		return
	}
	c := s.g.Components()
	if err := c.Status.Abort(s.held, c.Clock.ReadTS()); err != nil {
		s.t.Fatal(err)
	}
	if err := c.Status.Forget(s.held); err != nil {
		s.t.Fatal(err)
	}
	s.held = 0
}

// over writes p of node n twice at the length it has, each time in a transaction with n
// rewrites of other nodes: purge frees nothing for it, and leaves the links.
func (s *paStore) over(n uint64, others []uint64, writes int, abort bool) {
	s.t.Helper()
	ctx := s.t.Context()
	errAbort := errors.New("roll back")
	for i := range 2 {
		m := maps.Clone(s.model)
		err := s.g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			for j := range writes {
				id := others[j%len(others)]
				v := m[id]
				if j == 0 {
					id = n
					v = m[n]
					v.p = paText(byte('a'+i), len(v.p))
				} else {
					v.p = paText(byte('b'+i+j%7), 2300)
				}
				m[id] = v
				tx.NextStatement()
				if err := tx.SetNodeProperty(ctx, id, "p", lpg.StringValue(v.p)); err != nil {
					return err
				}
			}
			if abort {
				return errAbort
			}
			return nil
		})
		switch {
		case abort && errors.Is(err, errAbort):
		case err != nil:
			s.t.Fatalf("later transaction: %v", err)
		default:
			s.model = m
		}
		ffAwaitPurged(s.t, s.g)
	}
}

// check compares the content with the model and the health of the store.
func (s *paStore) check(when string) {
	s.t.Helper()
	ctx := s.t.Context()
	c := s.g.Components()
	tx, err := s.g.Begin(ctx)
	if err != nil {
		s.t.Fatalf("%s: begin: %v", when, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }() // read only
	nc := s.g.Kernel().NodeCursor()
	nc.Scan(ctx, tx.Snapshot(), 0, 0)
	var ids []uint64
	for nc.Next() {
		ids = append(ids, nc.ID())
	}
	err = nc.Err()
	nc.Close()
	if err != nil {
		s.t.Fatalf("%s: scan: %v", when, err)
	}
	slices.Sort(ids)
	if want := slices.Sorted(maps.Keys(s.model)); !slices.Equal(ids, want) {
		s.t.Fatalf("%s: nodes %v, want %v", when, ids, want)
	}
	for id, want := range s.model {
		props, err := tx.View().NodePropertiesOf(ctx, graph.NodeID(id))
		if err != nil {
			s.t.Fatalf("%s: node %d: %v", when, id, err)
		}
		labels, err := tx.View().NodeLabelsOf(ctx, graph.NodeID(id))
		if err != nil {
			s.t.Fatalf("%s: labels of node %d: %v", when, id, err)
		}
		slices.Sort(labels)
		p, _ := props["p"].String()
		q, _ := props["q"].String()
		if p != want.p || q != want.q || !slices.Equal(labels, want.labels) {
			s.t.Fatalf("%s: node %d has p %.8q (%d), q %d bytes, labels %v; want p %.8q (%d), q %d bytes, labels %v",
				when, id, p, len(p), len(q), labels, want.p, len(want.p), len(want.q), want.labels)
		}
	}
	if err := errors.Join(c.Purger.Err(), c.Undo.Err()); err != nil {
		s.t.Fatalf("%s: %v", when, err)
	}
}

// close closes the store and checks its files.
func (s *paStore) close(when string) {
	s.t.Helper()
	s.release()
	ffCloseClean(s.t, s.g)
	s.verify(when, false)
}

func (s *paStore) verify(when string, unclosed bool) {
	s.t.Helper()
	rep, err := storecheck.Check(s.t.Context(), storecheck.Input{FS: s.d.PageFS(), WALFS: s.d.WALFS(), Dir: ffDir, OnlyClosed: unclosed}, storecheck.LevelCrossRef)
	if err != nil {
		s.t.Fatalf("%s: check: %v", when, err)
	}
	if !rep.OK() {
		s.t.Fatalf("%s: check:\n%s", when, rep)
	}
}

// reopened writes in the opened store, waits for purge and closes it, twice.
func (s *paStore) reopened(when string) {
	s.t.Helper()
	marks := !s.legacy.Load()
	s.legacy.Store(false) // it is opened by the present code
	for i := range 2 {
		w := fmt.Sprintf("%s, open %d", when, i)
		s.open(nil)
		s.check(w)
		ffAwaitPurged(s.t, s.g)
		n := s.g.Components().Purger.Stats().Repeated
		if s.repeated += n; n > 0 && (marks || i > 0) {
			s.t.Fatalf("%s: %d purged transactions were walked again", w, n)
		}
		s.create(paNode{p: fmt.Sprint("new ", i), labels: []string{"L"}})
		s.check(w + ", written")
		s.close(w + ", closed")
	}
}

// hasWork reports whether the flag HAS_PURGE_WORK of T is set, which is the last transaction
// with an exact end, and whether T begins at the first position of a page. The page may be
// free, and is then not used again yet.
func (s *paStore) hasWork() (work, top bool) {
	s.t.Helper()
	c := s.g.Components()
	var img [pagefile.PageSize / 8]uint64
	for page := range c.Allocs[pagefile.FileKindUndo].Extent() {
		if pagefile.IsReservedPage(pagefile.FileKindUndo, page) {
			continue
		}
		if err := c.Pager.ReadPage(s.t.Context(), pagefile.FileKindUndo, page, &img); err != nil {
			s.t.Fatal(err)
		}
		hdr := [8]uint64(img[:8])
		pi := undo.DecodePageInfo(&hdr)
		if pi.Validate(page) != nil {
			continue // never written
		}
		for off := undo.PageHeaderBytes / 8; off < int(pi.Header.Lower)/8; off += int(img[off] >> 35) {
			if w := img[off:]; undo.Kind(w[0]&0xff) == undo.KindTxHdr && w[1] == s.last {
				return uint8(w[4]>>8)&undo.TxFlagHasPurgeWork != 0, off == undo.PageHeaderBytes/8
			}
		}
	}
	s.t.Fatal("the TXHDR of the transaction with the exact end is gone")
	return false, false
}

// lead commits a transaction that leaves room for no TXHDR in its last page: the head of the
// stream is then its end, in that page, and T begins the next one.
func (s *paStore) lead(pad uint64) {
	s.t.Helper()
	s.spare = 32
	s.exact(pad, 0, false, false, func(*paged.Tx[string, float64]) error { return nil })
	s.spare = 0
	ffAwaitPurged(s.t, s.g)
}

// paT is the case of one crash point: the shape of T, and what happened after it.
type paT struct {
	name   string
	shape  bool // the first case with this shape of T
	pages  int  // that T fills after its first one
	top    bool // T begins at the first position of a page
	writes int  // of each later transaction
	reuse  int  // later transactions that use the freed pages again
	abort  bool
	labels bool
}

// paBuild opens a store and brings it to the point where T, which writes node n, is committed.
func paBuild(t *testing.T, seed uint64, tc paT, legacy bool) (s *paStore, n uint64, others []uint64, commit func()) {
	t.Helper()
	s = paNew(t, seed)
	s.legacy.Store(legacy)
	n = s.create(paNode{p: paText('n', 500), q: "q", labels: []string{"L"}})
	pad := s.create(paNode{p: "pad", q: "q"})
	for range 5 {
		others = append(others, s.create(paNode{p: paText('o', 2300)}))
	}
	ffAwaitPurged(t, s.g)
	return s, n, others, func() {
		t.Helper()
		if tc.pages > 0 { // purge lags behind with the frees of T
			undo.SetPurgeHoldFrees(s.g.Components().Purger, func(st int) bool { return st == 0 })
		}
		s.exact(pad, tc.pages, tc.top, false, func(tx *paged.Tx[string, float64]) error {
			if tc.labels {
				if _, err := tx.RemoveLabel(t.Context(), n, "L"); err != nil {
					return err
				}
			}
			return tx.SetNodeProperty(t.Context(), n, "p", lpg.StringValue(paText('t', 700)))
		})
		v := s.model[n]
		v.p = paText('t', 700)
		if tc.labels {
			v.labels = nil
		}
		s.model[n] = v
	}
}

// TestPurge_NotWalkedAgainAfterOpen crashes or closes the store at each point between the purge
// of T and the reuse of the undo pages that its links lead to.
func TestPurge_NotWalkedAgainAfterOpen(t *testing.T) {
	env := testfw.Begin(t)
	seed := env.Rand().Uint64()
	cases := []paT{
		{name: "one page, freed", shape: true, writes: 60},
		{name: "one page, used again", writes: 60, reuse: 3, labels: true},
		{name: "one page, used again by the same writes rolled back", writes: 60, reuse: 1, abort: true},
		{name: "one page, not freed", writes: 2},
		{name: "one whole page, used again", shape: true, top: true, writes: 60, reuse: 3, labels: true},
		{name: "three pages, used again", shape: true, pages: 2, writes: 60, reuse: 3, labels: true},
	}
	ends := []struct {
		name  string
		short bool // of the durability of the mark
		end   func(s *paStore)
	}{
		{"close", false, func(s *paStore) { s.close("close") }},
		{"process", false, func(s *paStore) { s.d.CrashProcess(); ffCloseCrashed(s.t, s.g) }},
		{"host", true, func(s *paStore) { s.d.CrashHost(); ffCloseCrashed(s.t, s.g) }},
		{"write-back, host", true, func(s *paStore) { ffWriteBack(s.t, s.g); s.d.CrashHost(); ffCloseCrashed(s.t, s.g) }},
		{"log, host", true, func(s *paStore) {
			if err := s.g.Components().WAL.Sync(); err != nil {
				s.t.Fatal(err)
			}
			s.d.CrashHost()
			ffCloseCrashed(s.t, s.g)
		}},
		{"checkpoint, host", false, func(s *paStore) {
			if err := s.g.Components().Checkpoint.RunOnce(s.t.Context()); err != nil {
				s.t.Fatal(err)
			}
			s.d.CrashHost()
			ffCloseCrashed(s.t, s.g)
		}},
	}
	repeated, stale := uint64(0), 0
	for _, legacy := range []bool{false, true} {
		for _, tc := range cases {
			for _, e := range ends {
				if legacy && e.short { // the copies differ in the mark only, which is not there
					continue
				}
				for _, point := range []string{"purged", "used again"} {
					// The cases of one shape of T are the same up to "purged".
					if point == "purged" && !tc.shape || e.short && point != "purged" && tc.reuse == 0 {
						continue
					}
					name := fmt.Sprintf("%s/%s/%s", tc.name, point, e.name)
					if legacy {
						name = "older code/" + name
					}
					t.Run(name, func(t *testing.T) {
						testfw.Begin(t)
						s, n, others, commit := paBuild(t, seed, tc, legacy)
						commit()
						s.awaitDeferred()
						if work, top := s.hasWork(); work != legacy || tc.top && !top {
							t.Fatalf("HAS_PURGE_WORK of the purged transaction is %v, want %v; it begins a page: %v, want %v", work, legacy, top, tc.top)
						}
						if point == "used again" {
							s.hold()
							s.over(n, others, tc.writes, false)
							for range tc.reuse {
								s.over(n, others, tc.writes, tc.abort)
							}
							if _, _, lower, _ := s.tail(0); lower != pagefile.PageSize {
								t.Fatal("stream 0 was used")
							}
						}
						s.check("before")
						e.end(s)
						s.reopened("after")
						repeated += s.repeated
						if legacy && point == "used again" && tc.reuse > 0 {
							stale++
						}
					})
				}
			}
		}
	}
	t.Logf("%d opens met a transaction that the older code had purged", repeated)
	if repeated == 0 && stale > 0 {
		t.Error("no open met a stale link")
	}
}

// TestPurge_CopiesOfPurgedTransaction: a backup, a copy of the closed store, a copy as a killed
// process leaves it, and a repaired copy of that with a damaged log, each of a store in the
// state of #4111, are sound for check.Verify, open, and hold the content.
func TestPurge_CopiesOfPurgedTransaction(t *testing.T) {
	env := testfw.Begin(t)
	seed := env.Rand().Uint64()
	for _, legacy := range []bool{false, true} {
		for _, top := range []bool{false, true} {
			t.Run(fmt.Sprintf("older code %v/whole page %v", legacy, top), func(t *testing.T) {
				testfw.Begin(t)
				ctx := t.Context()
				s, n, others, commit := paBuild(t, seed, paT{top: top}, legacy)
				commit()
				s.awaitDeferred()
				s.hold()
				for range 4 {
					s.over(n, others, 60, false)
				}
				if err := s.d.MkdirAll("copies", 0); err != nil {
					t.Fatal(err)
				}
				if _, err := s.g.Components().Backup(ctx, "copies/backup", paged.BackupOptions{}); err != nil {
					t.Fatalf("backup: %v", err)
				}
				tmp := t.TempDir()
				paDump(t, s.d, "copies/backup", filepath.Join(tmp, "backup"))
				// The last commits lie after the last checkpoint: a cut there loses the
				// last one only.
				if err := s.g.Components().Checkpoint.RunOnce(ctx); err != nil {
					t.Fatal(err)
				}
				before := maps.Clone(s.model)
				s.create(paNode{p: "lost with the end of the log"})
				if err := s.g.Components().WAL.Sync(); err != nil {
					t.Fatal(err)
				}
				paDump(t, s.d, ffDir, filepath.Join(tmp, "killed"))
				paDump(t, s.d, ffDir, filepath.Join(tmp, "damaged"))
				s.close("close")
				paDump(t, s.d, ffDir, filepath.Join(tmp, "closed"))

				paDamageLastCommit(t, filepath.Join(tmp, "damaged"))
				rep, err := check.Repair(ctx, filepath.Join(tmp, "damaged"), filepath.Join(tmp, "repaired"), check.RepairOptions{CutLog: true})
				if err != nil {
					t.Fatalf("repair: %v", err)
				}
				if !rep.Verify.OK() {
					t.Fatalf("repaired copy: %+v", rep.Verify.Findings)
				}
				after := s.model
				for _, c := range []struct {
					name  string
					model map[uint64]paNode
				}{{"backup", before}, {"killed", after}, {"closed", after}, {"repaired", before}} {
					dir := filepath.Join(tmp, c.name)
					for i := range 2 {
						rep, err := check.Verify(ctx, dir, check.VerifyOptions{CrossReferences: true})
						if err != nil || !rep.OK() {
							t.Fatalf("%s, %d: Verify = %+v, %v", c.name, i, rep, err)
						}
						o, err := store.Open(dir, store.Options[string, float64]{Codec: txn.NewStringCodec()})
						if err != nil {
							t.Fatalf("%s, %d: open: %v", c.name, i, err)
						}
						x := &paStore{t: t, g: o.Paged(), model: maps.Clone(c.model)}
						ffAwaitPurged(t, x.g)
						x.check(fmt.Sprint(c.name, ", open ", i))
						if n := o.Paged().Components().Purger.Stats().Repeated; n > 0 && (!legacy || i > 0) {
							t.Errorf("%s, open %d: %d purged transactions were walked again", c.name, i, n)
						}
						if err := o.Close(); err != nil {
							t.Fatalf("%s, %d: close: %v", c.name, i, err)
						}
					}
				}
			})
		}
	}
}

// paDamageLastCommit changes a byte of the last COMMIT record in the log of the store in dir.
func paDamageLastCommit(t *testing.T, dir string) {
	t.Helper()
	walPath := filepath.Join(dir, paged.WALFileName)
	lg, err := wal.OpenLogWithOptions(walPath, wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatal(err)
	}
	var recs []wal.Frame
	for f := range lg.Frames() {
		recs = append(recs, f)
	}
	if err := lg.TailError(); err != nil {
		t.Fatal(err)
	}
	no, at := lg.TailSegment()
	if err := lg.Close(); err != nil {
		t.Fatal(err)
	}
	for _, f := range slices.Backward(recs) {
		at -= int64(wal.FrameSize(f))
		if rv, err := wal.DecodeRecord(f.Payload); err != nil || rv.Type() != wal.RecCommit {
			continue
		}
		seg := wal.SegmentPath(walPath, no)
		b, err := os.ReadFile(seg) //nolint:gosec // G304: the test's own store
		if err != nil {
			t.Fatal(err)
		}
		b[at+wal.PagedHeaderSize] ^= 4
		if err := os.WriteFile(seg, b, 0o600); err != nil { //nolint:gosec // G703: the test's own store
			t.Fatal(err)
		}
		return
	}
	t.Fatal("the log holds no commit")
}

// paDump copies the directory src of d to dst of the operating system.
func paDump(t *testing.T, d *simdisk.Disk, src, dst string) {
	t.Helper()
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatal(err)
	}
	es, err := d.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range es {
		from, to := path.Join(src, e.Name()), filepath.Join(dst, e.Name())
		if e.IsDir() {
			paDump(t, d, from, to)
			continue
		}
		b, err := d.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// TestPurge_CrashAroundPurgedRecord crashes the store on the purge goroutine, before and after
// the record that says that T is purged, with the log up to there durable or not.
func TestPurge_CrashAroundPurgedRecord(t *testing.T) {
	env := testfw.Begin(t)
	seed := env.Rand().Uint64()
	for _, tc := range []paT{{name: "one page"}, {name: "one whole page", top: true}, {name: "three pages", pages: 2}} {
		for _, after := range []bool{false, true} {
			for _, sync := range []bool{false, true} {
				for _, host := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/after %v/log durable %v/host %v", tc.name, after, sync, host), func(t *testing.T) {
						testfw.Begin(t)
						s, _, _, commit := paBuild(t, seed, tc, false)
						crashed := make(chan struct{})
						done := false
						step := func(marked bool) { // the lead of T defers no advance
							if marked != after || done {
								return
							}
							done = true
							if sync {
								if err := s.g.Components().WAL.Sync(); err != nil {
									t.Errorf("sync: %v", err)
								}
							}
							if host {
								s.d.CrashHost()
							} else {
								s.d.CrashProcess()
							}
							close(crashed)
						}
						s.step.Store(&step)
						commit()
						select {
						case <-crashed:
						case <-time.After(ffWait):
							t.Fatalf("no advance was deferred: %+v", s.g.Components().Purger.Stats())
						}
						ffCloseCrashed(t, s.g)
						s.step.Store(nil)
						s.reopened("after")
					})
				}
			}
		}
	}
}

// TestPurge_RolledBackWalkedAgainAfterOpen: a rolled-back T in the same place is walked again by
// each open. It gives back no id a second time, and removes nothing of others: neither index
// entries, nor adjacency, nor the tree of an index.
func TestPurge_RolledBackWalkedAgainAfterOpen(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	s := paNew(t, env.Rand().Uint64())
	n := s.create(paNode{p: paText('n', 500), labels: []string{"L"}})
	pad := s.create(paNode{p: "pad", q: "q"})
	ffAwaitPurged(t, s.g)
	var gone []uint64
	s.exact(pad, 0, false, true, func(tx *paged.Tx[string, float64]) error {
		gone = gone[:0]
		for range 20 {
			id, err := tx.CreateNode(ctx, []string{"L", "M"}, []paged.Property{{Key: "p", Value: lpg.StringValue("gone")}})
			if err != nil {
				return err
			}
			if _, err := tx.CreateRel(ctx, n, id, "R", 0, nil); err != nil {
				return err
			}
			gone = append(gone, id)
		}
		if _, err := tx.AddLabel(ctx, n, "M"); err != nil {
			return err
		}
		_, err := tx.CreateSchema(ctx, record.SchemaDef{Name: "x", Kind: record.SchemaIndex, Entity: record.SchemaNodes, SubKind: 2, TokenID: 1, PropKeyID: 1, State: record.SchemaPopulating})
		return err
	})
	s.awaitDeferred()
	s.hold()
	again := 0
	for range 10 { // the others stay free
		if id := s.create(paNode{p: "again", labels: []string{"L", "M"}}); slices.Contains(gone, id) {
			again++
		}
	}
	if again == 0 {
		t.Fatal("no id of the rolled-back transaction was given out again")
	}
	if _, err := s.g.CreateIndex(ctx, paged.IndexSpec{Name: "live", Token: "L", PropKey: "p", Entity: record.SchemaNodes, Kind: 2}); err != nil {
		t.Fatal(err)
	}
	s.close("close")
	for i := range 4 {
		// Purge waits until a writer has taken ids: the allocator takes several at a time, and
		// the slots of those not used yet are free.
		var wait atomic.Bool
		wait.Store(true)
		s.open(func(p *undo.Purger) {
			undo.SetPurgeLoadFault(p, func(uint64) error {
				if wait.Load() && p.Stats().Running {
					return pagecache.ErrWouldBlock
				}
				return nil
			})
		})
		s.hold() // T stays the last of its stream
		s.create(paNode{p: "first"})
		if st := s.g.Components().Purger.Stats(); st.Actions > 0 {
			t.Fatalf("purge did not wait: %+v", st)
		}
		wait.Store(false)
		ffAwaitPurged(t, s.g)
		if st := s.g.Components().Purger.Stats(); st.Actions == 0 {
			t.Fatalf("the rolled-back transaction was not walked again: %+v", st)
		}
		for j := range 40 { // the model refuses an id given out twice
			id := s.create(paNode{p: fmt.Sprint(i, " ", j), labels: []string{"L", "M"}})
			if j%3 == 0 {
				s.update(func(tx *paged.Tx[string, float64]) error { return tx.DetachDeleteNode(ctx, id) })
				delete(s.model, id)
			}
		}
		s.check(fmt.Sprint("open ", i))
		s.close(fmt.Sprint("closed ", i))
	}
}

// TestPurge_DeferredNeedsNoTimer: the end of the reader that holds T back is enough for the purge
// of T and its record, and the commit of the next transaction of the stream for the advance, while
// the worker does not wake by itself.
func TestPurge_DeferredNeedsNoTimer(t *testing.T) {
	testfw.Begin(t)
	ctx := t.Context()
	s, _, _, commit := paBuild(t, 1, paT{}, false)
	p := s.g.Components().Purger
	undo.SetPurgeIdle(p, time.Hour)
	reader, err := s.g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	commit()
	before := p.Stats()
	if before.Deferred != 0 {
		t.Fatalf("the reader does not hold the transaction: %+v", before)
	}
	if err := reader.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	dfAwait(t, s.g, "the purge after the end of the reader", func() bool { return p.Stats().Deferred > 0 })
	if work, _ := s.hasWork(); work {
		t.Error("HAS_PURGE_WORK is set after the purge")
	}
	from, _, _, _ := s.tail(0)
	s.create(paNode{p: "next"}) // in the stream of T
	dfAwait(t, s.g, "the advance after the next commit", func() bool {
		now, _, _, _ := s.tail(0)
		return now.Head != from.Head && now.FreeFrom != from.FreeFrom
	})
	s.close("close")
}

// TestReadLive_RefusesPurged: ReadLive refuses the record of a purged transaction, which Read
// still finds, in a page of the stream before its head and in a freed page, and the store goes
// on. It reads the record of a transaction that purge has yet to finish.
func TestReadLive_RefusesPurged(t *testing.T) {
	env := testfw.Begin(t)
	ctx := t.Context()
	s := paNew(t, env.Rand().Uint64())
	n := s.create(paNode{p: paText('n', 500)})
	c := s.g.Components()
	var nb record.NodeBuffer
	var rb undo.ReadBuffer
	link := func() (undo.Ptr, undo.Expect) {
		t.Helper()
		rec, err := c.Nodes.Read(ctx, n, &nb)
		if err != nil {
			t.Fatal(err)
		}
		return rec.Slot.Header.UndoPtr, undo.Expect{Kind: undo.KindUpdate, TargetKind: undo.TargetNode, TargetID: n}
	}
	reader, err := s.g.Begin(ctx) // holds purge back
	if err != nil {
		t.Fatal(err)
	}
	write := func(tx *paged.Tx[string, float64]) error {
		return tx.SetNodeProperty(ctx, n, "p", lpg.StringValue(paText('m', 500)))
	}
	s.update(write)
	p, want := link()
	if r, err := c.Undo.ReadLive(ctx, p, want, &rb); err != nil || r.Ptr != p {
		t.Fatalf("before the purge: %v, %v", r.Ptr, err)
	}
	if err := reader.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	ffAwaitPurged(t, s.g)
	refused := func(when, reason string) {
		t.Helper()
		if _, err := c.Undo.Read(ctx, p, want, &rb); err != nil {
			t.Fatalf("%s: Read: %v", when, err)
		}
		if _, err := c.Undo.ReadLive(ctx, p, want, &rb); !errors.Is(err, undo.ErrDeadLink) || !strings.Contains(err.Error(), reason) {
			t.Fatalf("%s: ReadLive = %v, want ErrDeadLink, %q", when, err, reason)
		}
		if err := c.Undo.Err(); err != nil {
			t.Fatalf("%s: the store stopped: %v", when, err)
		}
	}
	refused("purged", "before the head")
	s.update(func(tx *paged.Tx[string, float64]) error { // fills the page and more
		for range 300 {
			id, err := tx.CreateNode(ctx, nil, nil)
			if err != nil {
				return err
			}
			s.model[id] = paNode{}
		}
		return nil
	})
	ffAwaitPurged(t, s.g)
	ffCheckBaseline(t, s.g, false)
	refused("freed", "not ALLOCATED")
	s.close("close")
}

// TestPurge_RandomEndsAndOpens runs random histories with exact ends of pages, deletes, labels,
// chained values, rollbacks, crashes and opens, of a store that the older code may have
// written, against a model and the check of the files.
func TestPurge_RandomEndsAndOpens(t *testing.T) {
	env := testfw.Begin(t)
	for i := range testfw.AtLeast(env.Rand(), 2) {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			env := testfw.Begin(t)
			paRandom(t, env.Rand())
		})
	}
}

func paRandom(t *testing.T, r *rand.Rand) {
	t.Helper()
	ctx := t.Context()
	s := paNew(t, r.Uint64())
	pad := s.create(paNode{p: "pad", q: "q"})
	var ids []uint64
	for range 6 {
		ids = append(ids, s.create(paNode{p: paText('i', 500)}))
	}
	pick := func() int { return r.IntN(len(ids)) }
	lengths := []int{0, 8, 500, 500, 700, 2300, 2300, 9000, 40000}
	size := func(old string) int {
		if r.IntN(2) == 0 {
			return len(old)
		}
		return lengths[r.IntN(len(lengths))]
	}
	errAbort := errors.New("roll back")
	exact, opens, repeated := 0, 0, uint64(0)
	for op := range 100 {
		s.legacy.Store(r.IntN(2) == 0)
		switch k := r.IntN(20); {
		case k < 5 && s.held == 0: // T
			id := ids[pick()]
			v := s.model[id]
			v.p = paText(byte('A'+op%26), size(v.p))
			s.exact(pad, r.IntN(4)/3*r.IntN(3), r.IntN(3) == 0, false, func(tx *paged.Tx[string, float64]) error {
				return tx.SetNodeProperty(ctx, id, "p", lpg.StringValue(v.p))
			})
			s.model[id] = v
			exact++
			if r.IntN(4) > 0 {
				s.awaitDeferred()
			}
			s.hold()
			if n := len(v.p); n > 0 && n <= 2300 && r.IntN(4) > 0 {
				others := slices.DeleteFunc(slices.Clone(ids), func(o uint64) bool { return o == id })
				for range 1 + r.IntN(3) {
					s.over(id, others, 2+r.IntN(80), r.IntN(4) == 0)
				}
			}
		case k == 5:
			s.release()
		case k < 8: // open
			opens++
			switch r.IntN(4) {
			case 0:
				s.close(fmt.Sprint("op ", op))
			case 1:
				s.d.CrashProcess()
				ffCloseCrashed(t, s.g)
			case 2:
				if err := s.g.Components().Checkpoint.RunOnce(ctx); err != nil {
					t.Fatal(err)
				}
				s.d.CrashHost()
				ffCloseCrashed(t, s.g)
			default:
				s.d.CrashHost()
				ffCloseCrashed(t, s.g)
			}
			s.open(nil)
			s.check(fmt.Sprint("op ", op, ": opened"))
			if r.IntN(2) == 0 {
				ffAwaitPurged(t, s.g)
				repeated += s.g.Components().Purger.Stats().Repeated
			}
		default:
			m := maps.Clone(s.model)
			mine := slices.Clone(ids)
			abort := r.IntN(4) == 0
			err := s.g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
				for range 1 + r.IntN(4)*r.IntN(30) {
					tx.NextStatement()
					i := r.IntN(len(mine))
					id := mine[i]
					v := m[id]
					var err error
					switch r.IntN(12) {
					case 0:
						if err := tx.DetachDeleteNode(ctx, id); err != nil {
							return err
						}
						delete(m, id)
						v = paNode{p: paText('N', size(""))}
						if id, err = tx.CreateNode(ctx, nil, []paged.Property{{Key: "p", Value: lpg.StringValue(v.p)}}); err == nil {
							if _, ok := m[id]; ok {
								return fmt.Errorf("node id %d was given out twice", id)
							}
							mine[i] = id
						}
					case 1, 2:
						if len(v.labels) == 0 {
							v.labels = []string{"L"}
							_, err = tx.AddLabel(ctx, id, "L")
						} else {
							v.labels = nil
							_, err = tx.RemoveLabel(ctx, id, "L")
						}
					default:
						v.p = paText(byte('a'+r.IntN(26)), size(v.p))
						err = tx.SetNodeProperty(ctx, id, "p", lpg.StringValue(v.p))
					}
					if err != nil {
						return err
					}
					m[id] = v
				}
				if abort {
					return errAbort
				}
				return nil
			})
			switch {
			case abort && errors.Is(err, errAbort):
			case err != nil:
				t.Fatalf("op %d: %v", op, err)
			default:
				s.model, ids = m, mine
			}
			if r.IntN(2) == 0 {
				ffAwaitPurged(t, s.g)
			}
		}
	}
	s.check("end")
	s.close("end")
	s.reopened("after the history")
	t.Logf("%d transactions with an exact end, %d opens, at least %d of them met a transaction that the older code had purged", exact, opens, repeated)
}
