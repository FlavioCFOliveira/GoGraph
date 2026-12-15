package sim

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Tests of the paged engine on a SimDisk (sprint 382 task 3475): the data-file
// adapter (SimPageFS / SimPageFile), the torn in-place write model
// (CrashHostTorn), the process-incarnation binding of the paged filesystems,
// and crash recovery of a paged store whose data files and WAL live on the
// simulated disk.

// ---- adapter ----------------------------------------------------------------

func TestSimPageFileAdapter(t *testing.T) {
	t.Parallel()
	const p = "db/pages/f.bin"
	page := func(b byte) []byte { return bytes.Repeat([]byte{b}, pagefile.PageSize) }
	open := func(t *testing.T, d *SimDisk) pagefile.File {
		t.Helper()
		if err := d.MkdirAll("db/pages", 0); err != nil {
			t.Fatal(err)
		}
		f, err := d.PageFS().OpenFile(p, os.O_CREATE|os.O_RDWR, pagefile.NoCache)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		for _, dir := range []string{"db", "db/pages"} {
			if err := d.PageFS().SyncDir(dir); err != nil {
				t.Fatal(err)
			}
		}
		return f
	}
	cases := []struct {
		name string
		run  func(t *testing.T, d *SimDisk, f pagefile.File)
	}{
		{"positional read and write", func(t *testing.T, _ *SimDisk, f pagefile.File) {
			if n, err := f.WriteAt(page(2), pagefile.PageSize); err != nil || n != pagefile.PageSize {
				t.Fatalf("WriteAt page 1: n=%d err=%v", n, err)
			}
			if n, err := f.WriteAt(page(1), 0); err != nil || n != pagefile.PageSize {
				t.Fatalf("WriteAt page 0: n=%d err=%v", n, err)
			}
			buf := make([]byte, pagefile.PageSize)
			if _, err := f.ReadAt(buf, pagefile.PageSize); err != nil || !bytes.Equal(buf, page(2)) {
				t.Fatalf("ReadAt page 1: err=%v equal=%v", err, bytes.Equal(buf, page(2)))
			}
			if _, err := f.ReadAt(buf, 0); err != nil || !bytes.Equal(buf, page(1)) {
				t.Fatalf("ReadAt page 0: err=%v", err)
			}
			fi, err := f.Stat()
			if err != nil || fi.Size() != 2*pagefile.PageSize {
				t.Fatalf("Stat: size %v err %v, want %d", fi, err, 2*pagefile.PageSize)
			}
		}},
		{"read past end returns io.EOF", func(t *testing.T, _ *SimDisk, f pagefile.File) {
			if _, err := f.WriteAt([]byte("abc"), 0); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, 8)
			n, err := f.ReadAt(buf, 1)
			if n != 2 || !errors.Is(err, io.EOF) {
				t.Fatalf("ReadAt across EOF: n=%d err=%v, want 2 and io.EOF", n, err)
			}
		}},
		{"negative offsets refused", func(t *testing.T, _ *SimDisk, f pagefile.File) {
			if _, err := f.WriteAt([]byte{1}, -1); err == nil {
				t.Fatal("WriteAt(-1) succeeded")
			}
			if _, err := f.ReadAt(make([]byte, 1), -1); err == nil {
				t.Fatal("ReadAt(-1) succeeded")
			}
		}},
		{"truncate shrinks and grows", func(t *testing.T, _ *SimDisk, f pagefile.File) {
			if _, err := f.WriteAt(page(7), 0); err != nil {
				t.Fatal(err)
			}
			if err := f.Truncate(3 * pagefile.PageSize); err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, pagefile.PageSize)
			if _, err := f.ReadAt(buf, 2*pagefile.PageSize); err != nil || !bytes.Equal(buf, make([]byte, pagefile.PageSize)) {
				t.Fatalf("grown page not zero: err=%v", err)
			}
			if err := f.Truncate(10); err != nil {
				t.Fatal(err)
			}
			if fi, _ := f.Stat(); fi.Size() != 10 {
				t.Fatalf("size %d after shrink, want 10", fi.Size())
			}
		}},
		{"host crash loses an unsynced in-place overwrite", func(t *testing.T, d *SimDisk, f pagefile.File) {
			if _, err := f.WriteAt(page(1), 0); err != nil {
				t.Fatal(err)
			}
			if err := f.Sync(); err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteAt(page(9), 0); err != nil {
				t.Fatal(err)
			}
			d.CrashHost()
			got, err := d.ReadFile(p)
			if err != nil || !bytes.Equal(got, page(1)) {
				t.Fatalf("after host crash the page is not the synced image (err %v)", err)
			}
		}},
		{"host crash keeps a synced overwrite", func(t *testing.T, d *SimDisk, f pagefile.File) {
			for _, b := range []byte{1, 9} {
				if _, err := f.WriteAt(page(b), 0); err != nil {
					t.Fatal(err)
				}
				if err := f.Sync(); err != nil {
					t.Fatal(err)
				}
			}
			d.CrashHost()
			if got, _ := d.ReadFile(p); !bytes.Equal(got, page(9)) {
				t.Fatal("a synced overwrite did not survive the host crash")
			}
		}},
		{"process crash keeps an unsynced overwrite", func(t *testing.T, d *SimDisk, f pagefile.File) {
			if _, err := f.WriteAt(page(1), 0); err != nil {
				t.Fatal(err)
			}
			if err := f.Sync(); err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteAt(page(9), 0); err != nil {
				t.Fatal(err)
			}
			d.CrashProcess()
			if got, _ := d.ReadFile(p); !bytes.Equal(got, page(9)) {
				t.Fatal("a process crash lost bytes the kernel held")
			}
		}},
		{"a crash kills the incarnation's filesystem and files", func(t *testing.T, d *SimDisk, f pagefile.File) {
			old := d.PageFS()
			d.CrashProcess()
			if _, err := f.WriteAt([]byte{1}, 0); !errors.Is(err, ErrCrashedDisk) {
				t.Fatalf("WriteAt after crash: %v, want ErrCrashedDisk", err)
			}
			if err := f.Sync(); !errors.Is(err, ErrCrashedDisk) {
				t.Fatalf("Sync after crash: %v, want ErrCrashedDisk", err)
			}
			for name, op := range map[string]func() error{
				"OpenFile": func() error {
					_, err := old.OpenFile("db/pages/g.bin", os.O_CREATE|os.O_RDWR, pagefile.Buffered)
					return err
				},
				"Remove":   func() error { return old.Remove(p) },
				"Rename":   func() error { return old.Rename(p, "db/pages/h.bin") },
				"SyncDir":  func() error { return old.SyncDir("db/pages") },
				"MkdirAll": func() error { return old.MkdirAll("db/other") },
			} {
				if err := op(); !errors.Is(err, ErrCrashedDisk) {
					t.Fatalf("%s through a dead incarnation: %v, want ErrCrashedDisk", name, err)
				}
			}
			if d.Exists("db/pages/g.bin") || d.Exists("db/pages/h.bin") || d.Exists("db/other") || !d.Exists(p) {
				t.Fatal("a dead incarnation changed the namespace")
			}
			if _, err := d.PageFS().OpenFile(p, os.O_RDWR, pagefile.Buffered); err != nil {
				t.Fatalf("a new incarnation cannot open the file: %v", err)
			}
		}},
		{"invalid I/O mode refused", func(t *testing.T, d *SimDisk, _ pagefile.File) {
			if _, err := d.PageFS().OpenFile(p, os.O_RDWR, pagefile.IOMode(200)); err == nil {
				t.Fatal("OpenFile accepted an undefined I/O mode")
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := NewSimDisk(NewSeed(1), 0)
			f := open(t, d)
			tc.run(t, d, f)
		})
	}
}

func TestSimPagedWALFSIncarnation(t *testing.T) {
	t.Parallel()
	d := NewSimDisk(NewSeed(2), 0)
	wfs := d.PagedOptions(nil).WALFS
	if err := wfs.MkdirAll("db/wal.d"); err != nil {
		t.Fatal(err)
	}
	h, err := wfs.OpenFile("db/wal.d/a", os.O_CREATE|os.O_RDWR)
	if err != nil {
		t.Fatal(err)
	}
	d.CrashProcess()
	if _, err := h.Write([]byte{1}); !errors.Is(err, ErrCrashedDisk) {
		t.Fatalf("Write after crash: %v, want ErrCrashedDisk", err)
	}
	for name, op := range map[string]func() error{
		"OpenFile":      func() error { _, err := wfs.OpenFile("db/wal.d/b", os.O_CREATE|os.O_RDWR); return err },
		"Rename":        func() error { return wfs.Rename("db/wal.d/a", "db/wal.d/c") },
		"Remove":        func() error { return wfs.Remove("db/wal.d/a") },
		"ParentDirSync": func() error { return wfs.ParentDirSync("db/wal.d/a") },
		"ReadDir":       func() error { _, err := wfs.ReadDir("db/wal.d"); return err },
		"MkdirAll":      func() error { return wfs.MkdirAll("db/x") },
	} {
		if err := op(); !errors.Is(err, ErrCrashedDisk) {
			t.Fatalf("%s through a dead incarnation: %v, want ErrCrashedDisk", name, err)
		}
	}
	if !d.Exists("db/wal.d/a") || d.Exists("db/wal.d/b") || d.Exists("db/x") {
		t.Fatal("a dead incarnation changed the namespace")
	}
}

func TestSimDiskCrashHostTorn(t *testing.T) {
	t.Parallel()
	const p = "db/f.bin"
	// prepare writes a durable two-page file of 0x11 and overwrites page 1 in
	// place with 0x22 without a sync.
	prepare := func(t *testing.T) *SimDisk {
		t.Helper()
		d := NewSimDisk(NewSeed(3), 0)
		if err := d.MkdirAll("db", 0); err != nil {
			t.Fatal(err)
		}
		f, err := d.PageFS().OpenFile(p, os.O_CREATE|os.O_RDWR, pagefile.Buffered)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt(bytes.Repeat([]byte{0x11}, 2*pagefile.PageSize), 0); err != nil {
			t.Fatal(err)
		}
		if err := f.Sync(); err != nil {
			t.Fatal(err)
		}
		if err := d.DirSync("db"); err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt(bytes.Repeat([]byte{0x22}, pagefile.PageSize), pagefile.PageSize); err != nil {
			t.Fatal(err)
		}
		return d
	}
	const sectors = pagefile.PageSize / sectorSize
	for _, keep := range []int{1, sectors / 2, sectors - 1, sectors} {
		t.Run(fmt.Sprintf("keep %d sectors", keep), func(t *testing.T) {
			t.Parallel()
			d := prepare(t)
			if err := d.CrashHostTorn(SectorRun{Path: p, Off: pagefile.PageSize, Sectors: keep}); err != nil {
				t.Fatal(err)
			}
			got, err := d.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			want := bytes.Repeat([]byte{0x11}, 2*pagefile.PageSize)
			copy(want[pagefile.PageSize:], bytes.Repeat([]byte{0x22}, keep*sectorSize))
			if !bytes.Equal(got, want) {
				t.Fatalf("torn image differs from page 0 old, page 1 = %d new sectors then old", keep)
			}
			if n := d.LastCrashTornSectors(); n != int64(keep) {
				t.Fatalf("LastCrashTornSectors = %d, want %d", n, keep)
			}
			if d.LastCrashKind() != CrashKindHost {
				t.Fatalf("crash kind %v, want host", d.LastCrashKind())
			}
		})
	}
	t.Run("an unchanged run tears nothing", func(t *testing.T) {
		t.Parallel()
		d := prepare(t)
		if err := d.CrashHostTorn(SectorRun{Path: p, Off: 0, Sectors: 4}); err != nil {
			t.Fatal(err)
		}
		if n := d.LastCrashTornSectors(); n != 0 {
			t.Fatalf("LastCrashTornSectors = %d over unchanged sectors", n)
		}
		if got, _ := d.ReadFile(p); !bytes.Equal(got, bytes.Repeat([]byte{0x11}, 2*pagefile.PageSize)) {
			t.Fatal("unsynced overwrite outside the run survived")
		}
	})
	t.Run("a later plain crash resets the observable", func(t *testing.T) {
		t.Parallel()
		d := prepare(t)
		if err := d.CrashHostTorn(SectorRun{Path: p, Off: pagefile.PageSize, Sectors: 1}); err != nil {
			t.Fatal(err)
		}
		d.CrashHost()
		if n := d.LastCrashTornSectors(); n != 0 {
			t.Fatalf("LastCrashTornSectors = %d after a plain crash", n)
		}
	})
	for _, bad := range []struct {
		name string
		run  SectorRun
	}{
		{"missing file", SectorRun{Path: "db/none", Off: 0, Sectors: 1}},
		{"unaligned offset", SectorRun{Path: p, Off: 100, Sectors: 1}},
		{"no sectors", SectorRun{Path: p, Off: 0, Sectors: 0}},
		{"negative offset", SectorRun{Path: p, Off: -sectorSize, Sectors: 1}},
		{"past the durable image", SectorRun{Path: p, Off: pagefile.PageSize, Sectors: sectors + 1}},
	} {
		t.Run("refuses "+bad.name, func(t *testing.T) {
			t.Parallel()
			d := prepare(t)
			before := d.Snapshot()
			// A valid run first: an invalid run later in the list must still
			// leave the disk untouched.
			err := d.CrashHostTorn(SectorRun{Path: p, Off: pagefile.PageSize, Sectors: 1}, bad.run)
			if err == nil {
				t.Fatal("CrashHostTorn accepted an invalid run")
			}
			if d.LastCrashKind() != CrashKindNone {
				t.Fatalf("a refused CrashHostTorn crashed the disk (%v)", d.LastCrashKind())
			}
			if !maps.EqualFunc(before, d.Snapshot(), bytes.Equal) {
				t.Fatal("a refused CrashHostTorn changed the disk")
			}
		})
	}
}

// ---- paged store on the simulated disk ----------------------------------------

type simPGraph = paged.Graph[string, float64]

const simPagedDir = "db"

// simPagedBase is the engine configuration of the crash tests: a small page
// cache (eviction write-back happens), no background checkpoint (the tests
// checkpoint explicitly), the smallest WAL buffer.
func simPagedBase() *paged.Options {
	return &paged.Options{
		PageCacheBytes:     2 << 20,
		Streams:            16,
		WALBufferBytes:     wal.MinBufferBytes,
		CheckpointInterval: 1000 * time.Hour,
		CheckpointWALBytes: 1 << 40,
		Label:              "sim-paged",
	}
}

func simPagedCfg() paged.Config[string, float64] {
	return paged.Config[string, float64]{Codec: txn.NewStringCodec(), Weightless: true}
}

func openSimPagedT(t *testing.T, d *SimDisk) *simPGraph {
	t.Helper()
	g, err := OpenSimPaged(t.Context(), d, simPagedDir, simPagedCfg(), simPagedBase())
	if err != nil {
		t.Fatalf("open paged store on the sim disk: %v", err)
	}
	// Releases the store when the test fails before closing it; Close is
	// idempotent, so a test that closed it already changes nothing.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = g.Close(ctx) // cleanup after a failure: the failure is the report
	})
	return g
}

// simModel is the committed graph: node props and labels by user key, rels
// as canonical lines.
type simModel struct {
	nodes map[string]*simMNode
	rels  map[string]bool
}

type simMNode struct {
	labels map[string]bool
	props  map[string]lpg.PropertyValue
	id     uint64
}

func (m *simModel) clone() *simModel {
	c := &simModel{nodes: make(map[string]*simMNode, len(m.nodes)), rels: maps.Clone(m.rels)}
	for k, n := range m.nodes {
		c.nodes[k] = &simMNode{id: n.id, labels: maps.Clone(n.labels), props: maps.Clone(n.props)}
	}
	return c
}

func simFmtProps(p map[string]lpg.PropertyValue) string {
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(p)) {
		v := p[k]
		if i, ok := v.Int64(); ok {
			fmt.Fprintf(&b, "%s=i%d,", k, i)
		} else if s, ok := v.String(); ok {
			// Length, head and a hash of every byte: a large value that
			// lost or garbled a chain page or head run differs.
			h := fnv.New64a()
			_, _ = h.Write([]byte(s)) // hash.Hash.Write never fails
			fmt.Fprintf(&b, "%s=s%d:%x:%x,", k, len(s), s[:min(len(s), 4)], h.Sum64())
		} else if l, ok := v.List(); ok {
			h := fnv.New64a()
			for _, e := range l {
				i, _ := e.Int64()
				_, _ = fmt.Fprintf(h, "%d;", i) // hash.Hash.Write never fails
			}
			fmt.Fprintf(&b, "%s=l%d:%x,", k, len(l), h.Sum64())
		} else {
			fmt.Fprintf(&b, "%s=?%v,", k, v.Kind())
		}
	}
	return b.String()
}

// simLargeValues counts the committed values whose VE1 encoding is out of
// line (above record.BigValueBytes).
func simLargeValues(m *simModel) int {
	n := 0
	for _, nd := range m.nodes {
		for _, v := range nd.props {
			if b, err := record.AppendValue(nil, v); err == nil && len(b) > record.BigValueBytes {
				n++
			}
		}
	}
	return n
}

func (m *simModel) lines() []string {
	out := make([]string, 0, len(m.nodes)+len(m.rels))
	for k, n := range m.nodes {
		out = append(out, fmt.Sprintf("N %s %v {%s}", k, slices.Sorted(maps.Keys(n.labels)), simFmtProps(n.props)))
	}
	for r := range m.rels {
		out = append(out, r)
	}
	slices.Sort(out)
	return out
}

// simWorkload commits seeded transactions and keeps the committed model.
// With large, string values reach 40 KiB and list values are written too, so
// the workload drives packed chains (storage format 1.1 §10.5): head runs,
// whole chain pages, their rollback and their purge.
type simWorkload struct {
	g     *simPGraph
	m     *simModel
	seed  *Seed
	next  int
	large bool
}

// simLargeSizes are the string sizes of a large workload: out of line with a
// head only, with whole pages and a head, and with a whole-page remainder.
var simLargeSizes = [...]int{1100, 1740, 4200, 9000, 16400, 20000, 2*16336 - 4, 40000}

// largeString returns a string of n bytes drawn from the workload's seed.
func (w *simWorkload) largeString(n int) string {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('a' + w.seed.IntN(26))
	}
	return string(b)
}

func (w *simWorkload) commit(t *testing.T, n int) {
	t.Helper()
	for range n {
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
			t.Fatalf("commit: %v", err)
		}
		// A commit is acknowledged before the visibility frontier passes it;
		// the next transaction of this single writer must see it
		// (read-your-own-writes, paged.Graph.AwaitVisible).
		if err := w.g.AwaitVisible(t.Context(), ts); err != nil {
			t.Fatalf("await visible %d: %v", ts, err)
		}
		w.m = next
	}
}

func (w *simWorkload) op(ctx context.Context, tx *paged.Tx[string, float64], m *simModel) error {
	keys := slices.Sorted(maps.Keys(m.nodes))
	kind := w.seed.IntN(6)
	if len(keys) < 2 {
		kind = 0
	}
	if w.large && kind == 2 {
		kind = 3 // a large workload writes large values twice as often
	}
	switch kind {
	case 0, 1:
		key := fmt.Sprintf("k%04d", w.next)
		w.next++
		props := map[string]lpg.PropertyValue{"v": lpg.Int64Value(int64(w.seed.IntN(1000)))}
		id, _, err := tx.CreateKeyedNode(ctx, key, []string{"A"}, []paged.Property{{Key: "v", Value: props["v"]}})
		if err != nil {
			return fmt.Errorf("create %s: %w", key, err)
		}
		m.nodes[key] = &simMNode{id: id, labels: map[string]bool{"A": true}, props: props}
	case 2:
		k := keys[w.seed.IntN(len(keys))]
		v := lpg.Int64Value(int64(w.seed.IntN(1 << 20)))
		if err := tx.SetNodeProperty(ctx, m.nodes[k].id, "v", v); err != nil {
			return fmt.Errorf("set %s.v: %w", k, err)
		}
		m.nodes[k].props["v"] = v
	case 3:
		// A string long enough to need the dynamic store now and then.
		k := keys[w.seed.IntN(len(keys))]
		v := lpg.StringValue(strings.Repeat(string(rune('a'+w.seed.IntN(26))), 1+w.seed.IntN(600)))
		key := "s"
		if w.large {
			switch w.seed.IntN(3) {
			case 0:
				v = lpg.StringValue(w.largeString(simLargeSizes[w.seed.IntN(len(simLargeSizes))]))
			case 1:
				elems := make([]lpg.PropertyValue, 150+w.seed.IntN(2000))
				for i := range elems {
					elems[i] = lpg.Int64Value(int64(w.seed.IntN(1 << 30)))
				}
				key, v = "l", lpg.ListValue(elems)
			}
		}
		if err := tx.SetNodeProperty(ctx, m.nodes[k].id, key, v); err != nil {
			return fmt.Errorf("set %s.%s: %w", k, key, err)
		}
		m.nodes[k].props[key] = v
	case 4:
		k := keys[w.seed.IntN(len(keys))]
		n := m.nodes[k]
		if n.labels["B"] {
			return nil
		}
		if _, err := tx.AddLabel(ctx, n.id, "B"); err != nil {
			return fmt.Errorf("label %s: %w", k, err)
		}
		n.labels["B"] = true
	case 5:
		src, dst := keys[w.seed.IntN(len(keys))], keys[w.seed.IntN(len(keys))]
		id, err := tx.CreateRel(ctx, m.nodes[src].id, m.nodes[dst].id, "T", 0, nil)
		if err != nil {
			return fmt.Errorf("rel %s->%s: %w", src, dst, err)
		}
		m.rels[fmt.Sprintf("R %d %s->%s", id, src, dst)] = true
	}
	return nil
}

// dumpSimGraph renders the graph visible to a new transaction canonically,
// in the form of [simModel.lines].
func dumpSimGraph(t *testing.T, g *simPGraph) []string {
	t.Helper()
	ctx := t.Context()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // read-only transaction
	snap := tx.Snapshot()
	k := g.Kernel()
	resolve := func(kind record.TokenKind, id uint32) string {
		name, ok, err := g.Tokens().Resolve(ctx, kind, id)
		if err != nil || !ok {
			t.Fatalf("resolve token %v %d: %v (found %v)", kind, id, err, ok)
		}
		return name
	}
	keyOf := func(id uint64) string {
		key, ok, err := tx.NodeKey(ctx, id)
		if err != nil || !ok {
			t.Fatalf("key of node %d: %v (found %v)", id, err, ok)
		}
		return key
	}
	pc := k.PropertyCursor()
	defer pc.Close()
	var out []string
	nc := k.NodeCursor()
	defer nc.Close()
	nc.Scan(ctx, snap, 0, 0)
	for nc.Next() {
		ids, err := nc.Labels(nil)
		if err != nil {
			t.Fatalf("labels of node %d: %v", nc.ID(), err)
		}
		labels := make([]string, 0, len(ids))
		for _, id := range ids {
			labels = append(labels, resolve(record.TokenLabel, id))
		}
		slices.Sort(labels)
		if err := nc.Properties(pc); err != nil {
			t.Fatalf("properties of node %d: %v", nc.ID(), err)
		}
		props := map[string]lpg.PropertyValue{}
		for pc.Next() {
			v, err := pc.Value()
			if err != nil {
				t.Fatalf("property value: %v", err)
			}
			props[resolve(record.TokenPropKey, pc.Key())] = v
		}
		if err := pc.Err(); err != nil {
			t.Fatalf("property cursor: %v", err)
		}
		out = append(out, fmt.Sprintf("N %s %v {%s}", keyOf(nc.ID()), labels, simFmtProps(props)))
	}
	if err := nc.Err(); err != nil {
		t.Fatalf("node scan: %v", err)
	}
	rc := k.RelCursor()
	defer rc.Close()
	rc.Scan(ctx, snap, 0, 0)
	for rc.Next() {
		out = append(out, fmt.Sprintf("R %d %s->%s", rc.ID(), keyOf(rc.Source()), keyOf(rc.Target())))
	}
	if err := rc.Err(); err != nil {
		t.Fatalf("rel scan: %v", err)
	}
	slices.Sort(out)
	return out
}

func checkSimGraph(t *testing.T, g *simPGraph, m *simModel) {
	t.Helper()
	if out := g.Components().Recovery; out != nil {
		for _, e := range out.Losers {
			awaitSimLoserRollback(t, g, e.TxID)
		}
	}
	got, want := dumpSimGraph(t, g), m.lines()
	if !slices.Equal(got, want) {
		var b strings.Builder
		for _, l := range want {
			if !slices.Contains(got, l) {
				fmt.Fprintf(&b, "  missing: %s\n", l)
			}
		}
		for _, l := range got {
			if !slices.Contains(want, l) {
				fmt.Fprintf(&b, "  extra:   %s\n", l)
			}
		}
		t.Fatalf("recovered graph differs from the last committed state:\n%s", b.String())
	}
	order, err := g.Order(t.Context())
	if err != nil || order != uint64(len(m.nodes)) {
		t.Fatalf("count store order %d (err %v), want %d", order, err, len(m.nodes))
	}
	size, err := g.Size(t.Context())
	if err != nil || size != uint64(len(m.rels)) {
		t.Fatalf("count store size %d (err %v), want %d", size, err, len(m.rels))
	}
}

func awaitSimLoserRollback(t *testing.T, g *simPGraph, txid uint64) {
	t.Helper()
	c := g.Components()
	deadline := time.Now().Add(20 * time.Second)
	for {
		st, _ := c.Status.Resolve(txid)
		if st == mvcc.StatusAborted || st == mvcc.StatusAbsent {
			return
		}
		if err := c.Rollback.Err(); err != nil {
			t.Fatalf("rollback pool failed: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("rollback of %#x not finished: status %v", txid, st)
		}
		time.Sleep(time.Millisecond)
	}
}

// writeBackDirty writes every dirty page of g back to its data file without
// an fsync, as the evictor does: the pages are on the disk's live image and
// not on its durable one.
func writeBackDirty(t *testing.T, g *simPGraph) {
	t.Helper()
	c := g.Components()
	var frames []uint32
	for f := range c.Frames.DirtyFrames() {
		frames = append(frames, f)
	}
	for _, f := range frames {
		if err := c.Pager.WriteBack(t.Context(), f); err != nil {
			t.Fatalf("write back frame %d: %v", f, err)
		}
	}
}

// tornPage is a page whose in-place rewrite is not durable.
type tornPage struct {
	path string
	kind pagefile.FileKind
	page uint64
	last int // index of the last sector that differs from the durable image
}

// unsyncedPages lists the pages of the data files whose live image differs
// from the durable one inside the durable extent: rewritten in place and not
// fsynced.
func unsyncedPages(t *testing.T, d *SimDisk) []tornPage {
	t.Helper()
	var out []tornPage
	for _, k := range pagefile.FileKinds() {
		p := path.Join(simPagedDir, pagefile.PagesDir, k.String())
		live, err := d.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		dur, err := d.DurableImage(p)
		if err != nil {
			t.Fatalf("durable image of %s: %v", p, err)
		}
		n := min(len(live), len(dur)) / pagefile.PageSize
		for pg := range n {
			lo := pg * pagefile.PageSize
			a, b := live[lo:lo+pagefile.PageSize], dur[lo:lo+pagefile.PageSize]
			if bytes.Equal(a, b) {
				continue
			}
			last := -1
			for s := 0; s < pagefile.PageSize/sectorSize; s++ {
				if !bytes.Equal(a[s*sectorSize:(s+1)*sectorSize], b[s*sectorSize:(s+1)*sectorSize]) {
					last = s
				}
			}
			out = append(out, tornPage{path: p, kind: k, page: uint64(pg), last: last})
		}
	}
	return out
}

// pageCRC reports the checksum verdict of page pg of the file at p on d.
func pageCRC(t *testing.T, d *SimDisk, tp tornPage) error {
	t.Helper()
	b, err := d.ReadFile(tp.path)
	if err != nil {
		t.Fatal(err)
	}
	var pg [pagefile.PageSize]byte
	copy(pg[:], b[tp.page*pagefile.PageSize:])
	_, err = pagefile.VerifyCRC(&pg, tp.page, tp.kind)
	return err
}

// closeCrashed closes a store whose disk crashed: every I/O fails, and Close
// must still stop every goroutine and return.
func closeCrashed(t *testing.T, g *simPGraph) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_ = g.Close(ctx) // the store's I/O is dead: an error is the expected outcome
	if ctx.Err() != nil {
		t.Fatal("Close of a crashed store did not return before its deadline")
	}
}

func closeClean(t *testing.T, g *simPGraph) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := g.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestSimPagedCrashRecovery runs the paged store on a SimDisk and crashes it
// after a checkpoint and further committed transactions, then reopens it and
// compares the recovered graph with the last committed state.
//
//   - dirty in cache: the post-checkpoint pages were never written back; a
//     host crash leaves the checkpointed pages, and redo rebuilds the rest;
//   - lost write-back: the pages were written back in place but not fsynced,
//     and a host crash reverts them (lost writes);
//   - torn write-back: as lost write-back, but the first sectors of every
//     rewritten page reach the platter (CrashHostTorn): each torn page fails
//     its checksum and redo must rebuild it from its full-page image without
//     reading it; an open loser transaction is rolled back;
//   - process crash: kill -9, nothing written is lost.
//
// Not parallel: goleak checks that a crashed store's Close and the reopened
// store's Close leave no goroutine.
func TestSimPagedCrashRecovery(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	runSimPagedCrashRecovery(t, false)
}

// TestSimPagedCrashRecoveryLargeValues is TestSimPagedCrashRecovery over a
// workload of large values (task 3524): packed chains — head runs in shared
// dynamic pages and whole chain pages — survive every crash mode, a loser
// that wrote them is rolled back, and the recovered store keeps writing them.
//
// Not parallel, as TestSimPagedCrashRecovery.
func TestSimPagedCrashRecoveryLargeValues(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	runSimPagedCrashRecovery(t, true)
}

// runSimPagedCrashRecovery is the body of the crash-recovery tests; large
// selects the large-value workload.
func runSimPagedCrashRecovery(t *testing.T, large bool) {
	t.Helper()
	type mode int
	const (
		dirtyInCache mode = iota
		lostWriteBack
		tornWriteBack
		processCrash
	)
	cases := []struct {
		name string
		mode mode
	}{
		{"dirty in cache", dirtyInCache},
		{"lost write-back", lostWriteBack},
		{"torn write-back", tornWriteBack},
		{"process crash", processCrash},
	}
	ctx := t.Context()
	for _, tc := range cases {
		for _, seed := range []uint64{1, 2, 3} {
			t.Run(fmt.Sprintf("%s/seed=%d", tc.name, seed), func(t *testing.T) {
				d := NewSimDisk(NewSeed(seed^diskSeedMix), 0)
				if err := CreatePagedStore(ctx, d, simPagedDir, pagefile.WeightEncoding{Kind: pagefile.WeightNone}); err != nil {
					t.Fatal(err)
				}
				g := openSimPagedT(t, d)
				w := &simWorkload{g: g, m: &simModel{nodes: map[string]*simMNode{}, rels: map[string]bool{}}, seed: NewSeed(seed), large: large}
				w.commit(t, 12)
				if err := g.Components().Checkpoint.RunOnce(ctx); err != nil {
					t.Fatalf("checkpoint: %v", err)
				}
				w.commit(t, 8)
				if large {
					if !g.Components().Files.PacksChains() {
						t.Fatal("the store does not pack chains: the large-value scenario is vacuous")
					}
					n := simLargeValues(w.m)
					if n == 0 {
						t.Fatal("no committed value is out of line: the large-value scenario is vacuous")
					}
					t.Logf("committed out-of-line values: %d", n)
				}

				var loser *paged.Tx[string, float64]
				if tc.mode == tornWriteBack {
					// An open transaction whose writes reach the WAL (forced
					// by the write-back) and pages: recovery rolls it back.
					var err error
					if loser, err = g.Begin(ctx); err != nil {
						t.Fatal(err)
					}
					// Ends the transaction if the test fails before the crash
					// (Close waits for it); a no-op once rolled back.
					t.Cleanup(func() { _ = loser.Rollback(context.Background()) })
					for k, n := range w.m.nodes {
						if err := loser.SetNodeProperty(ctx, n.id, "v", lpg.Int64Value(-1)); err != nil {
							t.Fatalf("loser write %s: %v", k, err)
						}
						break
					}
					var props []paged.Property
					if large {
						// Packed chains of a loser: a head run alone, and
						// whole pages with a head run.
						props = []paged.Property{
							{Key: "s", Value: lpg.StringValue(w.largeString(3000))},
							{Key: "t", Value: lpg.StringValue(w.largeString(20000))},
						}
					}
					if _, _, err := loser.CreateKeyedNode(ctx, "loser", []string{"A"}, props); err != nil {
						t.Fatalf("loser create: %v", err)
					}
				}
				if tc.mode != dirtyInCache {
					writeBackDirty(t, g)
				}

				var torn []tornPage
				switch tc.mode {
				case dirtyInCache, lostWriteBack:
					pending := unsyncedPages(t, d)
					if tc.mode == lostWriteBack && len(pending) == 0 {
						t.Fatal("no page was rewritten in place without an fsync: the scenario is vacuous")
					}
					d.CrashHost()
					if left := unsyncedPages(t, d); len(left) != 0 {
						t.Fatalf("host crash kept %d unsynced pages", len(left))
					}
				case tornWriteBack:
					var runs []SectorRun
					for _, p := range unsyncedPages(t, d) {
						if p.last < 1 {
							continue // only the first sector differs: no torn state exists
						}
						keep := 1 + w.seed.IntN(p.last) // keeps sector 0, drops sector p.last
						runs = append(runs, SectorRun{Path: p.path, Off: int64(p.page) * pagefile.PageSize, Sectors: keep})
						torn = append(torn, p)
					}
					if len(runs) == 0 {
						t.Fatal("no page to tear: the scenario is vacuous")
					}
					if err := d.CrashHostTorn(runs...); err != nil {
						t.Fatal(err)
					}
					if d.LastCrashTornSectors() == 0 {
						t.Fatal("the crash tore no sector")
					}
					bad := 0
					for _, p := range torn {
						if pageCRC(t, d, p) != nil {
							bad++
						}
					}
					if bad == 0 {
						t.Fatal("no torn page fails its checksum: the scenario is vacuous")
					}
				case processCrash:
					d.CrashProcess()
				}
				if loser != nil {
					_ = loser.Rollback(context.Background()) // the store is dead; only releases the transaction
				}
				closeCrashed(t, g)

				g = openSimPagedT(t, d)
				rec := g.Components().Recovery
				if rec == nil {
					t.Fatal("reopen after a crash ran no recovery")
				}
				if tc.mode == tornWriteBack {
					if rec.Stats.Images == 0 {
						t.Fatal("recovery installed no full-page image over the torn pages")
					}
					if len(rec.Losers) == 0 {
						t.Fatal("recovery found no loser for the open transaction")
					}
				}
				t.Logf("nodes=%d rels=%d torn pages=%d torn sectors=%d recovery: records=%d images=%d inits=%d applied=%d skipped=%d losers=%d",
					len(w.m.nodes), len(w.m.rels), len(torn), d.LastCrashTornSectors(), rec.Stats.Records, rec.Stats.Images, rec.Stats.Inits,
					rec.Stats.Applied, rec.Stats.Skipped, len(rec.Losers))
				checkSimGraph(t, g, w.m)

				// The recovered store keeps working, and its state survives a
				// clean close and a reopen with every torn page repaired.
				w.g = g
				w.commit(t, 3)
				closeClean(t, g)
				for _, p := range torn {
					if err := pageCRC(t, d, p); err != nil {
						t.Fatalf("page %d of %s still torn after recovery and a clean close: %v", p.page, p.path, err)
					}
				}
				g = openSimPagedT(t, d)
				checkSimGraph(t, g, w.m)
				closeClean(t, g)
			})
		}
	}
}
