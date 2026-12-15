package paged_test

// propspace_test.go — props.bin space of large property values and the
// packed chains of storage format 1.1 (task 3524, decision D629): a value
// whose VE1 bytes exceed BigValueBytes keeps the remainder that does not fill
// a chain page in a dynamic run shared with other records.

import (
	"context"
	"fmt"
	"math/bits"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// propsUsage is the occupancy of props.bin: pages the space map marks other
// than FREE (reserved positions excluded), the OVERFLOW pages among them, the
// used units of its DYNAMIC pages, and the runs among those that are packed
// chains' head runs (owner kind CHAIN).
type propsUsage struct {
	byOwner                       map[uint64]int // head runs per owner
	pages, overflow, units, heads uint64
}

func propsUsageOf(t *testing.T, c *paged.Components) propsUsage {
	t.Helper()
	ext := c.Allocs[pagefile.FileKindProps].Extent()
	var img, pg [pagefile.PageSize / 8]uint64
	u := propsUsage{byOwner: map[uint64]int{}}
	for base := uint64(0); base < ext; base += pagefile.SpaceMapGroupPages {
		g := base / pagefile.SpaceMapGroupPages
		if err := c.Pager.ReadPage(t.Context(), pagefile.FileKindProps, pagefile.SpaceMapPageOf(g), &img); err != nil {
			t.Fatalf("read space map %d: %v", g, err)
		}
		for i := uint64(0); i < min(pagefile.SpaceMapGroupPages, ext-base); i++ {
			page := base + i
			if pagefile.IsReservedPage(pagefile.FileKindProps, page) {
				continue
			}
			word, shift, _ := pagefile.SpaceMapField(uint32(i))
			if pagefile.SpaceCodeAt(img[word], shift) == pagefile.SpaceFree {
				continue
			}
			u.pages++
			if err := c.Pager.ReadPage(t.Context(), pagefile.FileKindProps, page, &pg); err != nil {
				t.Fatalf("read props page %d: %v", page, err)
			}
			switch pagefile.HeaderFromWords([4]uint64(pg[:4])).Type {
			case pagefile.PageTypeOverflow:
				u.overflow++
			case pagefile.PageTypeDynamic:
				for _, w := range pg[4:8] {
					u.units += uint64(bits.OnesCount64(w))
				}
				u.heads += chainHeadRuns(&pg, u.byOwner)
			}
		}
	}
	return u
}

// chainHeadRuns counts the runs of owner kind CHAIN (3) of the dynamic page
// image pg, adding each to byOwner: runs are contiguous units, each starting
// with its 16-byte header (format §10.1).
func chainHeadRuns(pg *[pagefile.PageSize / 8]uint64, byOwner map[uint64]int) uint64 {
	var n uint64
	for u := 0; u < 255; {
		if pg[4+u/64]>>(u%64)&1 == 0 {
			u++
			continue
		}
		w1 := pg[8+u*8+1]
		if w1>>32&0xFF == uint64(record.OwnerChain) {
			n++
			byOwner[pg[8+u*8]]++
		}
		u += max(1, int(w1&0xFFFF))
	}
	return n
}

func openSpaceGraph(t *testing.T) *paged.Graph[string, int64] {
	t.Helper()
	opts := smallPaged()
	opts.PageCacheBytes = 64 << 20
	g, err := paged.OpenInMemory[string, int64](t.Context(), paged.Config[string, int64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec(),
	}, opts)
	if err != nil {
		t.Fatalf("paged.OpenInMemory: %v", err)
	}
	return g
}

func closeSpaceGraph(t *testing.T, g *paged.Graph[string, int64]) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := g.Close(ctx); err != nil {
		t.Errorf("Close: %v", err)
	}
}

// spaceString returns a string of n bytes varying with i.
func spaceString(i, n int) string {
	var b strings.Builder
	b.Grow(n + 9)
	for b.Len() < n {
		fmt.Fprintf(&b, "%08d-", i)
	}
	return b.String()[:n]
}

// spaceList returns a list of int64 whose VE1 encoding is about n bytes.
func spaceList(i, n int) lpg.PropertyValue {
	elems := make([]lpg.PropertyValue, 0, n/10+1)
	for j := 0; j*10 < n; j++ {
		elems = append(elems, lpg.Int64Value(int64(1)<<40+int64(i*7919+j)))
	}
	return lpg.ListValue(elems)
}

// spaceBytes returns n bytes varying with i.
func spaceBytes(i, n int) []byte {
	b := make([]byte, n)
	for j := range b {
		b[j] = byte(i*31 + j*7)
	}
	return b
}

// ve1Bytes returns the VE1 size of every value of props.
func ve1Bytes(t *testing.T, props []paged.Property) uint64 {
	t.Helper()
	var n uint64
	for _, p := range props {
		enc, err := record.AppendValue(nil, p.Value)
		if err != nil {
			t.Fatal(err)
		}
		n += uint64(len(enc))
	}
	return n
}

// writeValues commits n nodes with the properties mk(i), in batches, and
// returns their ids and the total VE1 bytes of the values.
func writeValues(t *testing.T, g *paged.Graph[string, int64], n int, mk func(i int) []paged.Property) (ids []uint64, valueBytes uint64) {
	t.Helper()
	ctx := t.Context()
	const batch = 256
	ids = make([]uint64, 0, n)
	for lo := 0; lo < n; lo += batch {
		var got []uint64
		ts, err := g.UpdateTS(ctx, func(tx *paged.Tx[string, int64]) error {
			got = got[:0]
			for i := lo; i < min(lo+batch, n); i++ {
				id, err := tx.CreateNode(ctx, nil, mk(i))
				if err != nil {
					return err
				}
				got = append(got, id)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := g.AwaitVisible(ctx, ts); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, got...)
	}
	for i := range n {
		valueBytes += ve1Bytes(t, mk(i))
	}
	return ids, valueBytes
}

// readView pins a snapshot of g and returns its read view and release.
func readView[N comparable](t *testing.T, g *paged.Graph[N, int64]) (*paged.ReadView[N, int64], func()) {
	t.Helper()
	s := g.BeginRead()
	v, ok := g.PagedView(s).(*paged.ReadView[N, int64])
	if !ok {
		g.EndRead(s)
		t.Fatal("paged view of a snapshot is not a *paged.ReadView")
	}
	return v, func() { g.EndRead(s) }
}

// checkNodeProps fails unless node id holds exactly want.
func checkNodeProps[N comparable](t *testing.T, g *paged.Graph[N, int64], id uint64, want []paged.Property) {
	t.Helper()
	v, done := readView(t, g)
	defer done()
	got, err := v.NodePropertiesOf(t.Context(), graphID(id))
	if err != nil {
		t.Fatalf("properties of node %d: %v", id, err)
	}
	checkProps(t, fmt.Sprintf("node %d", id), got, want)
}

func checkProps(t *testing.T, what string, got map[string]lpg.PropertyValue, want []paged.Property) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s has %d properties, want %d", what, len(got), len(want))
	}
	for _, p := range want {
		g, ok := got[p.Key]
		if !ok || !reflect.DeepEqual(g, p.Value) {
			t.Fatalf("%s property %q differs (present %v)", what, p.Key, ok)
		}
	}
}

// awaitUsage notifies purge until props.bin returns to want's units and
// overflow pages, or fails after a deadline.
func awaitUsage(t *testing.T, c *paged.Components, want propsUsage) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		got := propsUsageOf(t, c)
		if got.units == want.units && got.overflow == want.overflow && got.heads == want.heads {
			return
		}
		if err := c.Purger.Err(); err != nil {
			t.Fatalf("purge failed: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("props.bin usage %+v never returned to %+v: purge %+v", got, want, c.Purger.Stats())
		}
		c.Purger.Notify()
		time.Sleep(time.Millisecond)
	}
}

// TestPropsSpaceReport prints props.bin bytes per value size. It runs only
// with GOGRAPH_PROPSPACE_REPORT=1 (measurement, task 3524).
func TestPropsSpaceReport(t *testing.T) {
	if os.Getenv("GOGRAPH_PROPSPACE_REPORT") == "" {
		t.Skip("measurement: set GOGRAPH_PROPSPACE_REPORT=1")
	}
	sizes := []int{64, 256, 512, 1000, 1100, 1740, 2048, 3000, 4200, 8192, 16000, 16384, 20000, 32768, 65536}
	t.Logf("%-6s %8s %6s %12s %12s %8s", "kind", "size", "n", "valueB/val", "propsB/val", "ratio")
	for _, kind := range []string{"string", "list"} {
		for _, s := range sizes {
			n := max(256, (8<<20)/s)
			g := openSpaceGraph(t)
			before := propsUsageOf(t, g.Components())
			_, vb := writeValues(t, g, n, func(i int) []paged.Property {
				if kind == "string" {
					return []paged.Property{{Key: "v", Value: lpg.StringValue(spaceString(i, s))}}
				}
				return []paged.Property{{Key: "v", Value: spaceList(i, s)}}
			})
			pages := propsUsageOf(t, g.Components()).pages - before.pages
			per := float64(pages*pagefile.PageSize) / float64(n)
			vper := float64(vb) / float64(n)
			t.Logf("%-6s %8d %6d %12.0f %12.0f %8.2f", kind, s, n, vper, per, per/vper)
			closeSpaceGraph(t, g)
		}
	}
}

// mixedProps is the property set of node i of the mixed workload: a short
// title, an abstract whose size cycles from 1.1 KiB to 20 KiB, a list of
// about 1.5 KiB and, for every third node, bytes of about 3 KiB.
func mixedProps(i int) []paged.Property {
	sizes := [...]int{1100, 1740, 2600, 4200, 9000, 20000}
	p := []paged.Property{
		{Key: "title", Value: lpg.StringValue(spaceString(i, 60))},
		{Key: "abstract", Value: lpg.StringValue(spaceString(i, sizes[i%len(sizes)]))},
		{Key: "refs", Value: spaceList(i, 1500)},
	}
	if i%3 == 0 {
		p = append(p, paged.Property{Key: "blob", Value: lpg.BytesValue(spaceBytes(i, 3000))})
	}
	return p
}

// TestPackedValuesSpaceBound is the space regression test of task 3524: in a
// format 1.1 store, large values cost about their bytes in props.bin. Before
// packed chains a 1.7 KiB value took a whole 16 KiB page (about 9.4 times its
// bytes) and the mixed workload 4.7 times its bytes.
func TestPackedValuesSpaceBound(t *testing.T) {
	t.Parallel()
	t.Run("mixed", func(t *testing.T) {
		t.Parallel()
		g := openSpaceGraph(t)
		defer closeSpaceGraph(t, g)
		if minor := g.Components().Files.FormatMinor(); minor != pagefile.FormatMinorPackedChains {
			t.Fatalf("a new store has format minor %d, want %d", minor, pagefile.FormatMinorPackedChains)
		}
		before := propsUsageOf(t, g.Components())
		const n = 600
		ids, vb := writeValues(t, g, n, mixedProps)
		used := (propsUsageOf(t, g.Components()).pages - before.pages) * pagefile.PageSize
		ratio := float64(used) / float64(vb)
		t.Logf("mixed: %d nodes, %d value bytes, %d props.bin bytes, ratio %.2f", n, vb, used, ratio)
		if ratio > 1.4 {
			t.Errorf("props.bin holds %.2f times the value bytes of the mixed workload, want at most 1.4", ratio)
		}
		for _, i := range []int{0, 1, 4, 5, n - 1} {
			checkNodeProps(t, g, ids[i], mixedProps(i))
		}
	})
	t.Run("1.7KiB", func(t *testing.T) {
		t.Parallel()
		g := openSpaceGraph(t)
		defer closeSpaceGraph(t, g)
		before := propsUsageOf(t, g.Components())
		const n = 1000
		mk := func(i int) []paged.Property {
			return []paged.Property{{Key: "abstract", Value: lpg.StringValue(spaceString(i, 1740))}}
		}
		ids, vb := writeValues(t, g, n, mk)
		used := (propsUsageOf(t, g.Components()).pages - before.pages) * pagefile.PageSize
		ratio := float64(used) / float64(vb)
		t.Logf("1.7 KiB: %d value bytes, %d props.bin bytes, ratio %.2f", vb, used, ratio)
		if ratio > 1.2 {
			t.Errorf("props.bin holds %.2f times the bytes of 1.7 KiB values, want at most 1.2", ratio)
		}
		checkNodeProps(t, g, ids[n/2], mk(n/2))
	})
}

// boundarySizes are VE1 payload sizes around the packed-chain boundaries:
// just out of line, the largest head, the first length with a whole-page
// remainder, one page, one page plus a head, and several pages.
var boundarySizes = []int{
	1030,
	record.MaxChainHeadBytes - 4,
	record.MaxChainHeadBytes + 10,
	record.ChainPayloadBytes - 4,
	record.ChainPayloadBytes + 100,
	2*record.ChainPayloadBytes - 4,
	2*record.ChainPayloadBytes + 7000,
	65536,
}

// boundaryProps is a value of every kind that may go out of line, at size n.
func boundaryProps(i, n int) []paged.Property {
	return []paged.Property{
		{Key: "s", Value: lpg.StringValue(spaceString(i, n))},
		{Key: "b", Value: lpg.BytesValue(spaceBytes(i, n))},
		{Key: "l", Value: spaceList(i, n)},
	}
}

// manyProps is a node whose block holds k out-of-line values of 2 KiB and a
// few inline ones: with k above record.MaxPackedChains the writer falls back
// to whole-page chains; the block itself exceeds PropBlockMaxBytes and is
// chained (PROPS_CHAIN).
func manyProps(i, k int) []paged.Property {
	p := make([]paged.Property, 0, k+3)
	for j := range k {
		p = append(p, paged.Property{Key: fmt.Sprintf("big%02d", j), Value: lpg.StringValue(spaceString(i+j, 2000))})
	}
	for j := range 3 {
		p = append(p, paged.Property{Key: fmt.Sprintf("small%d", j), Value: lpg.StringValue(spaceString(i, 900))})
	}
	return p
}

// TestPackedChainsRoundTrip writes values at every packed-chain boundary on
// nodes and relationships, a chained block with packed values, and a record
// with more out-of-line values than record.MaxPackedChains; reads them back,
// replaces and removes some, then deletes everything and checks that purge
// returns every unit and chain page to props.bin.
func TestPackedChainsRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	g := openSpaceGraph(t)
	defer closeSpaceGraph(t, g)
	c := g.Components()
	base := propsUsageOf(t, c)

	type item struct {
		props []paged.Property
		id    uint64
		rel   bool
	}
	items := make([]*item, 0, 2*len(boundarySizes)+3)
	for i, n := range boundarySizes {
		items = append(items, &item{props: boundaryProps(i, n)}, &item{props: boundaryProps(i+100, n), rel: true})
	}
	items = append(items,
		&item{props: manyProps(7, 4)},
		&item{props: manyProps(9, record.MaxPackedChains+4)},
		&item{props: manyProps(11, 6), rel: true},
	)
	var hub uint64
	commit := func(fn func(tx *paged.Tx[string, int64]) error) {
		t.Helper()
		ts, err := g.UpdateTS(ctx, fn)
		if err != nil {
			t.Fatal(err)
		}
		if err := g.AwaitVisible(ctx, ts); err != nil {
			t.Fatal(err)
		}
	}
	commit(func(tx *paged.Tx[string, int64]) error {
		var err error
		if hub, err = tx.CreateNode(ctx, nil, nil); err != nil {
			return err
		}
		for _, it := range items {
			if it.rel {
				it.id, err = tx.CreateRel(ctx, hub, hub, "T", 0, it.props)
			} else {
				it.id, err = tx.CreateNode(ctx, nil, it.props)
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	check := func() {
		t.Helper()
		v, done := readView(t, g)
		defer done()
		for _, it := range items {
			var got map[string]lpg.PropertyValue
			var err error
			if it.rel {
				got, err = v.RelPropertiesOf(ctx, it.id)
			} else {
				got, err = v.NodePropertiesOf(ctx, graphID(it.id))
			}
			if err != nil {
				t.Fatalf("read %d: %v", it.id, err)
			}
			checkProps(t, fmt.Sprintf("record %d (rel %v)", it.id, it.rel), got, it.props)
		}
	}
	check()
	u := propsUsageOf(t, c)
	if u.heads == base.heads {
		t.Fatal("no head run was written: the store does not pack chains")
	}
	for _, it := range items {
		if n := u.byOwner[it.id]; !it.rel && n > record.MaxPackedChains {
			t.Errorf("node %d holds %d packed chains, above the cap %d", it.id, n, record.MaxPackedChains)
		}
	}
	capped := items[len(items)-2]
	if n := u.byOwner[capped.id]; n != record.MaxPackedChains {
		t.Errorf("node %d with %d out-of-line values holds %d packed chains, want the cap %d",
			capped.id, len(capped.props), n, record.MaxPackedChains)
	}

	// Replace values (large by large, large by small) and remove one; the
	// replaced versions' chains are purge's.
	commit(func(tx *paged.Tx[string, int64]) error {
		for i, it := range items {
			var err error
			switch i % 3 {
			case 0:
				nv := lpg.StringValue(spaceString(i+500, 3000+i*997))
				it.props[0].Value = nv
				err = setProp(ctx, tx, it.rel, it.id, it.props[0].Key, nv)
			case 1:
				nv := lpg.StringValue("short")
				it.props[0].Value = nv
				err = setProp(ctx, tx, it.rel, it.id, it.props[0].Key, nv)
			case 2:
				key := it.props[1].Key
				it.props = append(it.props[:1], it.props[2:]...)
				if it.rel {
					_, err = tx.RemoveRelProperty(ctx, it.id, key)
				} else {
					_, err = tx.RemoveNodeProperty(ctx, it.id, key)
				}
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
	check()

	commit(func(tx *paged.Tx[string, int64]) error {
		for _, it := range items {
			if !it.rel {
				if err := tx.DeleteNode(ctx, it.id); err != nil {
					return err
				}
			}
		}
		return tx.DetachDeleteNode(ctx, hub)
	})
	awaitUsage(t, c, base)
}

func setProp(ctx context.Context, tx *paged.Tx[string, int64], rel bool, id uint64, key string, v lpg.PropertyValue) error {
	if rel {
		return tx.SetRelProperty(ctx, id, key, v)
	}
	return tx.SetNodeProperty(ctx, id, key, v)
}

// TestPackedChainsRollback rolls back a transaction that wrote packed chains
// (new nodes, a relationship, and a value replaced on a committed node): every
// head run and chain page it wrote is freed by rollback, and the committed
// value is intact.
func TestPackedChainsRollback(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	g := openSpaceGraph(t)
	defer closeSpaceGraph(t, g)
	c := g.Components()
	keep := []paged.Property{{Key: "v", Value: lpg.StringValue(spaceString(1, 5000))}}
	ids, _ := writeValues(t, g, 1, func(int) []paged.Property { return keep })
	base := propsUsageOf(t, c)

	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Ends the transaction when the test fails before its rollback (Close
	// waits for it); a no-op once rolled back.
	defer func() { _ = tx.Rollback(context.Background()) }()
	for i, n := range boundarySizes {
		id, err := tx.CreateNode(ctx, nil, boundaryProps(i, n))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.CreateRel(ctx, id, ids[0], "T", 0, boundaryProps(i+50, n)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.CreateNode(ctx, nil, manyProps(3, record.MaxPackedChains+2)); err != nil {
		t.Fatal(err)
	}
	if err := tx.SetNodeProperty(ctx, ids[0], "v", lpg.StringValue(spaceString(2, 7000))); err != nil {
		t.Fatal(err)
	}
	if u := propsUsageOf(t, c); u.heads == base.heads || u.overflow == base.overflow {
		t.Fatalf("the transaction wrote no head run or chain page: %+v, before %+v", u, base)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	// Rollback runs in the rollback pool; purge then releases the ids.
	awaitUsage(t, c, base)
	checkNodeProps(t, g, ids[0], keep)
}

// rewriteFormatMinor rewrites page 0 of every data file of the closed store
// in dir with format minor minor, as a store created by an older build.
func rewriteFormatMinor(t *testing.T, dir string, minor uint16) {
	t.Helper()
	for _, k := range pagefile.FileKinds() {
		p := filepath.Join(dir, pagefile.PagesDir, k.String())
		f, err := os.OpenFile(p, os.O_RDWR, 0) //nolint:gosec // G304: a data file of the test's own t.TempDir store
		if err != nil {
			t.Fatal(err)
		}
		var page [pagefile.PageSize]byte
		if _, err := f.ReadAt(page[:], 0); err != nil {
			t.Fatal(err)
		}
		h, err := pagefile.DecodeFileHeader(&page, k)
		if err != nil {
			t.Fatal(err)
		}
		h.FormatMinor = minor
		if err := pagefile.EncodeFileHeader(h, &page); err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteAt(page[:], 0); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// TestFormat10StoreStaysWholePage opens a store of format 1.0 (created before
// packed chains): it opens, its large values are written as whole-page chains
// as before, and they read back across a reopen.
func TestFormat10StoreStaysWholePage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "db")
	o, err := store.OpenPaged(dir, intStoreOptions(), smallPaged())
	if err != nil {
		t.Fatal(err)
	}
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatal(err)
	}
	rewriteFormatMinor(t, dir, pagefile.FormatMinorWholeChains)

	const n = 20
	mk := func(i int) []paged.Property {
		return []paged.Property{{Key: "v", Value: lpg.StringValue(spaceString(i, 1740))}}
	}
	var ids []uint64
	for round := range 2 {
		o, err := store.OpenPaged(dir, intStoreOptions(), smallPaged())
		if err != nil {
			t.Fatalf("open a format 1.0 store (round %d): %v", round, err)
		}
		g := o.Paged()
		c := g.Components()
		if minor := c.Files.FormatMinor(); minor != pagefile.FormatMinorWholeChains {
			t.Fatalf("format minor %d after reopen, want %d", minor, pagefile.FormatMinorWholeChains)
		}
		if round == 0 {
			before := propsUsageOf(t, c)
			ts, err := g.UpdateTS(ctx, func(tx *paged.Tx[int, int64]) error {
				for i := range n {
					id, err := tx.CreateNode(ctx, nil, mk(i))
					if err != nil {
						return err
					}
					ids = append(ids, id)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := g.AwaitVisible(ctx, ts); err != nil {
				t.Fatal(err)
			}
			after := propsUsageOf(t, c)
			if after.overflow-before.overflow != n || after.heads != before.heads {
				t.Errorf("format 1.0 store: %d chain pages and %d head runs for %d values, want %d pages and no head run",
					after.overflow-before.overflow, after.heads-before.heads, n, n)
			}
		}
		for i, id := range ids {
			checkNodeProps(t, g, id, mk(i))
		}
		if err := o.CloseCtx(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

// graphID converts a record id to the graph.NodeID the read view takes.
func graphID(id uint64) graph.NodeID { return graph.NodeID(id) }
