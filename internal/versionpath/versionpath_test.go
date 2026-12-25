package versionpath

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// chain is the version chain of one record: the undo records of its writes, oldest first.
type chain struct {
	id   uint64
	recs []undo.Record
}

func (c *chain) head() undo.Record { return c.recs[len(c.recs)-1] }

// world is an undo store with a commit-status table, for Paths. A record that purge has freed is
// gone: reading it is an error, as it is in the store.
type world struct {
	r      *rand.Rand
	recs   map[undo.Ptr]*undo.Record
	ts     map[uint64]uint64 // commit timestamps; none for a transaction in flight
	forget bool              // the table does not know the commits: after a restart
	clock  uint64
	page   uint64
	fail   int // the read that fails, counted down
}

func newWorld(r *rand.Rand) *world {
	return &world{r: r, recs: map[undo.Ptr]*undo.Record{}, ts: map[uint64]uint64{}}
}

var errBusy = errors.New("the page is busy")

func (w *world) RecordBound() int64 { return int64(len(w.recs)) }

func (w *world) Read(_ context.Context, ptr undo.Ptr, want undo.Expect, _ *undo.ReadBuffer) (undo.Record, error) {
	w.fail--
	if w.fail == 0 {
		return undo.Record{}, errBusy
	}
	r := w.recs[ptr]
	if r == nil {
		return undo.Record{}, fmt.Errorf("record %#x is freed", uint64(ptr))
	}
	if r.TargetID != want.TargetID || want.TxID != 0 && !mvcc.SameTx(want.TxID, r.TxID) {
		return undo.Record{}, fmt.Errorf("record %#x is another one", uint64(ptr))
	}
	return *r, nil
}

func (w *world) ReadLive(ctx context.Context, ptr undo.Ptr, want undo.Expect, buf *undo.ReadBuffer) (undo.Record, error) {
	return w.Read(ctx, ptr, want, buf)
}

func (w *world) Resolve(stamp uint64) (mvcc.TxStatus, uint64) {
	switch ts := w.ts[stamp]; {
	case ts == 0:
		return mvcc.StatusActive, 0
	case w.forget:
		return mvcc.StatusAbsent, 0
	default:
		return mvcc.StatusCommitted, ts
	}
}

func (w *world) begin() uint64 {
	w.clock++
	return mvcc.MakeTxID(1, w.clock, 0)
}

func (w *world) commit(tx uint64) { w.clock++; w.ts[tx] = w.clock }

// write adds n versions of c by tx.
func (w *world) write(c *chain, tx uint64, n int) {
	for range n {
		w.page++
		ptr := undo.MakePtr(1+w.r.Uint64N(1<<30), 64) // one that was freed may come again
		for w.recs[ptr] != nil {
			ptr = undo.MakePtr(1+w.r.Uint64N(1<<30), 64)
		}
		r := undo.Record{Ptr: ptr, PageSeq: w.page, TxID: tx, TargetID: c.id, TargetKind: undo.TargetNode, Kind: undo.KindUpdate}
		if len(c.recs) > 0 {
			r.PrevHeader[1] = uint64(c.head().Ptr)
		}
		c.recs = append(c.recs, r)
		w.recs[r.Ptr] = &r
	}
}

func (w *world) paths() Paths {
	return New(w, w, func([undo.RecordHeaderWords]uint64) bool { return false })
}

// purge asks p for what replaced record i of c, as its purge does.
func (w *world) purge(t *testing.T, p *Paths, c *chain, i, steps int) {
	t.Helper()
	rec, tx, head := c.recs[i], undo.PurgeTx{TxID: c.recs[i].TxID, CommitTS: w.ts[c.recs[i].TxID], State: undo.TxCommitted}, c.head()
	for {
		r, ok, err := p.Find(t.Context(), tx, &rec, head.Ptr, head.TxID, steps, nil)
		if errors.Is(err, ErrMore) || errors.Is(err, errBusy) {
			continue
		}
		if err != nil || !ok || r.Ptr != c.recs[i+1].Ptr {
			t.Fatalf("version %d of %d: %#x, %t, %v; want %#x", i, len(c.recs), uint64(r.Ptr), ok, err, uint64(c.recs[i+1].Ptr))
		}
		return
	}
}

// free frees the records of c below i, which are purged.
func (w *world) free(c *chain, i int) {
	for k := range c.recs[:i] {
		delete(w.recs, c.recs[k].Ptr)
	}
	c.recs = c.recs[i:]
}

// TestFindInAnyOrderOfEvents grows some chains, by small and large transactions, while purge
// follows and skips versions, a writer is in flight or rolls back, and reads fail. Find must name
// the right record, and never read one that is freed, which the world reports.
func TestFindInAnyOrderOfEvents(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for range testfw.AtLeast(r, 30) {
		w := newWorld(r)
		p := w.paths()
		chains := make([]*chain, 1+r.IntN(4))
		fly := make([]uint64, len(chains))
		for i := range chains {
			chains[i] = &chain{id: uint64(i + 1)}
			tx := w.begin()
			w.write(chains[i], tx, 1)
			w.commit(tx)
		}
		skip := []int{1, 3, 200}[r.IntN(3)]
		w.forget = r.IntN(4) == 0
		// Purge goes in commit order over all chains.
		oldest := func() (c, end int) {
			c = -1
			for i, ch := range chains {
				tx := ch.recs[0].TxID
				if w.ts[tx] == 0 || len(ch.recs) < 2 {
					continue
				}
				if c < 0 || w.ts[tx] < w.ts[chains[c].recs[0].TxID] {
					c = i
				}
			}
			if c >= 0 {
				recs := chains[c].recs
				for end < len(recs) && recs[end].TxID == recs[0].TxID {
					end++
				}
			}
			return c, end
		}
		for range 400 {
			i := r.IntN(len(chains))
			c := chains[i]
			switch op := r.IntN(10); {
			case op < 4 && fly[i] == 0:
				tx := w.begin()
				w.write(c, tx, 1+r.IntN(1+r.IntN(300)))
				w.commit(tx)
			case op == 4 && fly[i] == 0:
				fly[i] = w.begin()
				w.write(c, fly[i], 1+r.IntN(50))
			case op == 5 && fly[i] != 0:
				w.write(c, fly[i], 1+r.IntN(50))
			case op == 6 && fly[i] != 0:
				if r.IntN(2) == 0 {
					w.commit(fly[i])
				} else {
					for len(c.recs) > 0 && c.head().TxID == fly[i] {
						delete(w.recs, c.head().Ptr)
						c.recs = c.recs[:len(c.recs)-1]
					}
				}
				fly[i] = 0
			default:
				for range r.IntN(20) {
					n, end := oldest()
					if n < 0 {
						break
					}
					for k := 0; k < min(end, len(chains[n].recs)-1); k++ {
						if r.IntN(skip) == 0 {
							w.fail = r.IntN(40) // now and then none
							w.purge(t, &p, chains[n], k, r.IntN(3)*7)
							w.fail = 0
						}
					}
					// The newest committed version stays: a rollback makes it the head again.
					if end == len(chains[n].recs) || w.ts[chains[n].recs[end].TxID] == 0 {
						end--
					}
					if end == 0 {
						break
					}
					w.free(chains[n], end)
				}
			}
		}
	}
}

// TestCostDoesNotGrowWithTheChain: the records read for a version are few and the steps kept
// bounded, for one long chain, for many at once, and when purge skips most versions.
func TestCostDoesNotGrowWithTheChain(t *testing.T) {
	env := testfw.Begin(t)
	for _, tc := range []struct{ chains, versions, perTx, skip int }{
		{1, 1000, 1, 1}, {1, 200_000, 1, 1}, {1, 200_000, 200_000, 1}, {1, 200_000, 1, 1000}, {1, 200_000, 200_000, 1000},
		{300, 1000, 1, 1}, {1500, 200, 2, 1},
	} {
		t.Run(fmt.Sprintf("%d chains of %d versions, %d by a transaction, one of %d purged", tc.chains, tc.versions, tc.perTx, tc.skip), func(t *testing.T) {
			w := newWorld(env.Fork())
			p := w.paths()
			cs := make([]*chain, tc.chains)
			for i := range cs {
				cs[i] = &chain{id: uint64(i + 1)}
			}
			for v := 0; v < tc.versions; v += tc.perTx {
				tx := w.begin()
				for _, c := range cs {
					w.write(c, tx, tc.perTx)
				}
				w.commit(tx)
			}
			for v := range tc.versions - 1 {
				if v%tc.skip != 0 {
					continue
				}
				for _, c := range cs {
					w.purge(t, &p, c, v, 0)
				}
				if p.n > maxSteps {
					t.Fatalf("%d steps kept, at most %d wanted", p.n, maxSteps)
				}
			}
			n := 0
			for _, c := range p.kept {
				n += c.size()
			}
			total := tc.chains * tc.versions
			t.Logf("%.2f records read for each version, %d steps left", float64(p.Reads)/float64(total), p.n)
			if n != p.n {
				t.Errorf("%d steps kept, %d counted", n, p.n)
			}
			if int(p.Reads) > 5*total {
				t.Errorf("%d records read for %d versions", p.Reads, total)
			}
		})
	}
}

// TestPathsMatchNoReusedPointer: undo space is reused, transaction ids are not.
func TestPathsMatchNoReusedPointer(t *testing.T) {
	env := testfw.Begin(t)
	w := newWorld(env.Rand())
	p := w.paths()
	c := &chain{id: 1}
	for range 20 {
		tx := w.begin()
		w.write(c, tx, 1)
		w.commit(tx)
	}
	w.purge(t, &p, c, 0, 0)
	rec := c.recs[2]
	rec.TxID = mvcc.MakeTxID(1, 1000, 0)
	head := c.head()
	if by, ok := p.kept[target{id: 1, kind: undo.TargetNode}].superseder(&rec, &p.n); ok {
		t.Errorf("a new record at the pointer of an old one matched the step before %#x", uint64(by.Ptr))
	}
	rec = c.recs[2]
	rec.TargetID = 2
	if _, _, err := p.Find(t.Context(), undo.PurgeTx{}, &rec, head.Ptr, 1, 0, nil); err == nil {
		t.Error("the path of one record served another")
	}
}
