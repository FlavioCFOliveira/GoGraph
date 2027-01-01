package paged

// White-box tests of the index build's merge sizing (task 3727): the merge
// of an external sort fits the memory the build can hold, by smaller buffers
// and then a smaller fan-in, and gives every byte back; the buffer that
// writes a spilled run is charged while the run is written (rmp #3747).
//
// Layer: short.

import (
	"bytes"
	"io"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
)

// TestMergePlan: the plan keeps the full fan-in and buffer when they fit,
// halves the buffer first, then lowers the fan-in, and never goes below two
// readers of sortMinIOBuffer bytes.
func TestMergePlan(t *testing.T) {
	env := testfw.Begin(t)
	for _, tc := range []struct {
		name       string
		runs       int
		avail      int64
		fanIn, buf int
	}{
		{"unbounded", 10, math.MaxInt64, 10, sortIOBuffer},
		{"unbounded many runs", 100, math.MaxInt64, sortMaxFanIn, sortIOBuffer},
		{"single pass exact", 10, 10 * sortIOBuffer, 10, sortIOBuffer},
		{"single pass halved", 10, 10*sortIOBuffer - 1, 10, sortIOBuffer / 2},
		{"multi pass exact", 100, (sortMaxFanIn + 1) * sortIOBuffer, sortMaxFanIn, sortIOBuffer},
		{"minimum buffer full fan-in", 64, 64 * sortMinIOBuffer, 64, sortMinIOBuffer},
		{"minimum buffer lower fan-in", 100, 64 * sortMinIOBuffer, 63, sortMinIOBuffer},
		{"floor", 100, 0, 2, sortMinIOBuffer},
		{"one run", 1, 0, 1, sortMinIOBuffer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fanIn, buf := mergePlan(tc.runs, tc.avail)
			if fanIn != tc.fanIn || buf != tc.buf {
				t.Fatalf("mergePlan(%d, %d) = (%d, %d), want (%d, %d)", tc.runs, tc.avail, fanIn, buf, tc.fanIn, tc.buf)
			}
		})
	}
	// Property: whenever the floor fits, the plan fits, within the bounds.
	r := env.Rand()
	for range 1000 {
		runs := 1 + r.IntN(500)
		avail := 3*sortMinIOBuffer + r.Int64N(16<<20)
		fanIn, buf := mergePlan(runs, avail)
		if m := mergeBytes(runs, fanIn, buf); m > avail {
			t.Fatalf("mergePlan(%d, %d) = (%d, %d) needs %d bytes", runs, avail, fanIn, buf, m)
		}
		if fanIn > min(runs, sortMaxFanIn) || fanIn < min(runs, 2) || buf < sortMinIOBuffer || buf > sortIOBuffer {
			t.Fatalf("mergePlan(%d, %d) = (%d, %d) outside its bounds", runs, avail, fanIn, buf)
		}
	}
}

// TestKeySorterTightBudget: a sort charged to a pool with sortMinChunkBytes +
// 32 KiB — the chunk and half of one full-size merge buffer — spills more
// runs than its merge can read at once, merges them in several passes within
// the pool, yields every key in order, and holds nothing after release. Before
// task 3727 its merge asked for (sortMaxFanIn+1)·sortIOBuffer and was refused.
func TestKeySorterTightBudget(t *testing.T) {
	env := testfw.Begin(t)
	const (
		limit   = sortMinChunkBytes + 32<<10
		keyLen  = 100
		minRuns = 40
		keys    = minRuns * (sortMinChunkBytes/(sortRecHeader+keyLen) + 1)
	)
	pool := memtrack.NewPool(limit)
	ctx, stmt, err := pool.Begin(t.Context(), sortMinChunkBytes, time.Second, 0)
	if err != nil {
		t.Fatalf("pool.Begin: %v", err)
	}
	defer stmt.Close()
	mem := new(memtrack.Local)
	mem.Bind(stmt)
	defer mem.Close()
	s := newKeySorter(osRuns{parent: env.TempDir()}, mem, pool, sortMinChunkBytes)
	defer func() {
		if err := s.release(); err != nil {
			t.Errorf("release: %v", err)
		}
	}()

	r := env.Rand()
	want := make([][]byte, keys)
	for i := range want {
		k := make([]byte, keyLen)
		for j := range k {
			k[j] = byte(r.Uint32())
		}
		want[i] = k
		if err := s.add(k, btree.EntryFlags(0)); err != nil {
			t.Fatalf("add key %d: %v", i, err)
		}
	}
	slices.SortFunc(want, bytes.Compare)
	spilled := len(s.runs) + 1 // sorted spills the last chunk
	fanIn, _ := mergePlan(spilled, limit)
	if spilled <= fanIn {
		t.Fatalf("%d runs fit one merge pass of fan-in %d: the multi-pass merge is not exercised", spilled, fanIn)
	}

	entries, err := s.sorted(ctx)
	if err != nil {
		t.Fatalf("sorted under a %d-byte pool: %v", limit, err)
	}
	if s.held > limit || s.held >= (sortMaxFanIn+1)*sortIOBuffer {
		t.Fatalf("merge holds %d bytes; want at most the pool's %d", s.held, limit)
	}
	i := 0
	for e, err := range entries {
		if err != nil {
			t.Fatalf("merge: %v", err)
		}
		if i >= len(want) || !bytes.Equal(e.Key, want[i]) {
			t.Fatalf("entry %d out of order or extra", i)
		}
		i++
	}
	if i != len(want) {
		t.Fatalf("merge yielded %d entries, want %d", i, len(want))
	}
	if err := stmt.Refused(); err != nil {
		t.Fatalf("statement refused a grant: %v", err)
	}
	if err := s.release(); err != nil {
		t.Fatalf("release: %v", err)
	}
	if u := mem.Used(); u != 0 {
		t.Fatalf("sort still holds %d bytes after release", u)
	}
}

// chargeProbe is a runStore that records the bytes the sort holds in its
// budget each time a run file is created, that is while a run is written.
type chargeProbe struct {
	runStore
	mem      *memtrack.Local
	atCreate []int64
}

func (p *chargeProbe) create(dir string) (string, io.WriteCloser, error) {
	p.atCreate = append(p.atCreate, p.mem.Used())
	return p.runStore.create(dir)
}

// TestKeySorterChargesSpillBuffer (rmp #3747): while a full chunk is written
// as a run, the sort holds the entries plus the run writer's buffer in its
// budget, within the chunk it was admitted — sortIOBuffer for a 1 MiB chunk,
// an eighth of a sortMinChunkBytes chunk under a pool that only fits that
// chunk — and gives the buffer back once the run is written. Before the fix
// the 64 KiB buffer was never charged, above the admitted chunk.
func TestKeySorterChargesSpillBuffer(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		name  string
		limit int64
		chunk int
		buf   int64
	}{
		{"roomy", 64 << 20, 1 << 20, sortIOBuffer},
		{"tight", sortMinChunkBytes + 32<<10, sortMinChunkBytes, sortMinChunkBytes / 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := testfw.Begin(t)
			pool := memtrack.NewPool(tc.limit)
			_, stmt, err := pool.Begin(t.Context(), int64(tc.chunk), time.Second, 0)
			if err != nil {
				t.Fatalf("pool.Begin: %v", err)
			}
			defer stmt.Close()
			mem := new(memtrack.Local)
			mem.Bind(stmt)
			defer mem.Close()
			probe := &chargeProbe{runStore: osRuns{parent: env.TempDir()}, mem: mem}
			s := newKeySorter(probe, mem, pool, tc.chunk)
			defer func() {
				if err := s.release(); err != nil {
					t.Errorf("release: %v", err)
				}
			}()
			r := env.Rand()
			key := make([]byte, 100)
			for n := 0; len(s.runs) == 0; n++ {
				if n > 2*tc.chunk/len(key) {
					t.Fatalf("no spill after %d keys of %d bytes into a %d-byte chunk", n, len(key), tc.chunk)
				}
				for j := range key {
					key[j] = byte(r.Uint32())
				}
				before := mem.Used()
				if err := s.add(key, btree.EntryFlags(0)); err != nil {
					t.Fatalf("add key %d: %v", n, err)
				}
				if len(s.runs) == 0 {
					continue
				}
				// This add spilled the chunk before appending its key, into
				// the capacity the chunk already held: no new entry charge.
				if buf := probe.atCreate[0] - before; buf != tc.buf {
					t.Fatalf("run writer charged %d bytes while the run was written, want %d", buf, tc.buf)
				}
				if after := mem.Used(); after != before {
					t.Fatalf("sort holds %d bytes after the spill, want the entries' %d: the writer buffer was not given back", after, before)
				}
			}
			if peak := probe.atCreate[0]; peak > int64(tc.chunk) {
				t.Fatalf("spill held %d bytes, above the admitted %d-byte chunk", peak, tc.chunk)
			}
			if err := stmt.Refused(); err != nil {
				t.Fatalf("statement refused a grant: %v", err)
			}
		})
	}
}
