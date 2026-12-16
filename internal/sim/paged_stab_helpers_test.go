package sim

// paged_stab_helpers_test.go — helpers shared by the paged-engine
// stabilisation families (sprint 382 tasks 3511–3517): a seeded store on a
// SimDisk with its committed model, the crash modes, a scan that returns its
// error instead of failing the test, and the WAL file layout.

import (
	"context"
	"errors"
	"fmt"
	"path"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// simWALBase is the WAL base path of the store at simPagedDir.
var simWALBase = path.Join(simPagedDir, paged.WALFileName)

// newSimPagedStore creates a committed, empty, weightless paged store on a new
// SimDisk, calls arm (nil for none) before the first open, opens it, and
// returns the disk and a workload over the store with an empty model.
func newSimPagedStore(t *testing.T, seed uint64, arm func(d *SimDisk)) (*SimDisk, *simWorkload) {
	t.Helper()
	d := NewSimDisk(NewSeed(seed^diskSeedMix), 0)
	if err := CreatePagedStore(t.Context(), d, simPagedDir, pagefile.WeightEncoding{Kind: pagefile.WeightNone}); err != nil {
		t.Fatal(err)
	}
	if arm != nil {
		arm(d)
	}
	g := openSimPagedT(t, d)
	return d, &simWorkload{g: g, m: &simModel{nodes: map[string]*simMNode{}, rels: map[string]bool{}}, seed: NewSeed(seed)}
}

// checkpointSim runs one explicit fuzzy checkpoint of g and fails on error.
func checkpointSim(t *testing.T, g *simPGraph) {
	t.Helper()
	if err := g.Components().Checkpoint.RunOnce(t.Context()); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
}

// simCrashMode is how a SimDisk is crashed under a running store.
type simCrashMode int

const (
	// simCrashHost is a power failure: every unsynced byte is lost.
	simCrashHost simCrashMode = iota
	// simCrashTorn is a power failure during the in-place write-back of
	// pages: the first sectors of every rewritten, unsynced page reach the
	// platter and the rest are lost. With no such page it is simCrashHost.
	simCrashTorn
	// simCrashProcess is kill -9: nothing the kernel holds is lost.
	simCrashProcess
)

func (m simCrashMode) String() string {
	switch m {
	case simCrashHost:
		return "host"
	case simCrashTorn:
		return "torn"
	case simCrashProcess:
		return "process"
	}
	return fmt.Sprintf("mode(%d)", int(m))
}

var simCrashModes = []simCrashMode{simCrashHost, simCrashTorn, simCrashProcess}

// crashSim crashes d in mode and returns the number of pages torn (0 unless
// mode is simCrashTorn and an unsynced page rewrite existed). rng draws how
// many sectors of each torn page reach the platter.
func crashSim(t *testing.T, d *SimDisk, mode simCrashMode, rng *Seed) int {
	t.Helper()
	switch mode {
	case simCrashProcess:
		d.CrashProcess()
		return 0
	case simCrashTorn:
		var runs []SectorRun
		for _, p := range unsyncedPages(t, d) {
			if p.last < 1 {
				continue // only sector 0 differs: no torn state exists
			}
			runs = append(runs, SectorRun{Path: p.path, Off: int64(p.page) * pagefile.PageSize, Sectors: 1 + rng.IntN(p.last)})
		}
		if len(runs) > 0 {
			if err := d.CrashHostTorn(runs...); err != nil {
				t.Fatal(err)
			}
			return len(runs)
		}
	}
	d.CrashHost()
	return 0
}

// reopenRecovered reopens the store on d after a crash, checks that it holds
// exactly the acknowledged model of w, and points w at the new graph.
func reopenRecovered(t *testing.T, d *SimDisk, w *simWorkload) {
	t.Helper()
	w.g = openSimPagedT(t, d)
	checkSimGraph(t, w.g, w.m)
}

// scanSimStore reads every node (key, labels, properties) and relationship
// (endpoints, properties) visible to a new transaction of g and returns the
// first error, without failing the test: it is how a family observes a read
// the store must refuse.
func scanSimStore(ctx context.Context, g *simPGraph) (err error) {
	tx, err := g.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, tx.Rollback(context.WithoutCancel(ctx))) }()
	snap := tx.Snapshot()
	k := g.Kernel()
	pc := k.PropertyCursor()
	defer pc.Close()
	nc := k.NodeCursor()
	defer nc.Close()
	nc.Scan(ctx, snap, 0, 0)
	var ids []uint32
	for nc.Next() {
		if ids, err = nc.Labels(ids[:0]); err != nil {
			return err
		}
		if _, _, err = tx.NodeKey(ctx, nc.ID()); err != nil {
			return err
		}
		if err = nc.Properties(pc); err != nil {
			return err
		}
		for pc.Next() {
			if _, err = pc.Value(); err != nil {
				return err
			}
		}
		if err = pc.Err(); err != nil {
			return err
		}
	}
	if err = nc.Err(); err != nil {
		return err
	}
	rc := k.RelCursor()
	defer rc.Close()
	rc.Scan(ctx, snap, 0, 0)
	for rc.Next() {
		if err = rc.Properties(pc); err != nil {
			return err
		}
		for pc.Next() {
			if _, err = pc.Value(); err != nil {
				return err
			}
		}
		if err = pc.Err(); err != nil {
			return err
		}
	}
	return rc.Err()
}

// simActiveSegment returns the last WAL segment on d that holds a frame, and
// its live size.
func simActiveSegment(t *testing.T, d *SimDisk) (string, int64) {
	t.Helper()
	segs := simWALSegments(d, simWALBase)
	for i := len(segs) - 1; i >= 0; i-- {
		b, err := d.ReadFile(segs[i])
		if err != nil {
			t.Fatal(err)
		}
		if len(b) > simWALSegmentHeader {
			return segs[i], int64(len(b))
		}
	}
	t.Fatalf("no WAL segment holds a frame: %v", segs)
	return "", 0
}

// simDataFile returns the path of data file k of the store on d.
func simDataFile(k pagefile.FileKind) string {
	return path.Join(simPagedDir, pagefile.PagesDir, k.String())
}

// simTokenName resolves a token id of g, failing the test on error.
func simTokenName(t *testing.T, g interface {
	Tokens() *record.TokenStore
}, kind record.TokenKind, id uint32) string {
	t.Helper()
	name, ok, err := g.Tokens().Resolve(t.Context(), kind, id)
	if err != nil || !ok {
		t.Fatalf("resolve token %v %d: %v (found %v)", kind, id, err, ok)
	}
	return name
}

// tryCommit commits one seeded transaction like [simWorkload.commit] but
// returns its error instead of failing the test; the model advances only when
// the commit is acknowledged.
func (w *simWorkload) tryCommit(t *testing.T) error {
	t.Helper()
	var next *simModel
	ts, err := w.g.UpdateTS(t.Context(), func(tx *paged.Tx[string, float64]) error {
		next = w.m.clone()
		for range 1 + w.seed.IntN(4) {
			if err := w.op(t.Context(), tx, next); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if err := w.g.AwaitVisible(t.Context(), ts); err != nil {
		return err
	}
	w.m = next
	return nil
}
