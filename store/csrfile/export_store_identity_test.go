package csrfile

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// identityStore is a paged store holding a shape, with labels "Even" and
// "Three" on keys divisible by 2 and 3 and relationship types "A"/"B"
// alternating by creation index.
type identityStore struct {
	g    *paged.Graph[int, int64]
	snap mvcc.Snapshot
}

// openIdentityStore loads sh into an in-memory paged store (weighted or not,
// with or without the D18 copy) and pins a snapshot; released with t.
func openIdentityStore(t *testing.T, sh shapegen.Shape[int, int64], weighted bool, wc record.WeightCopy) identityStore {
	t.Helper()
	ctx := context.Background()
	lg, err := sh.Build(adjlist.Config{})
	if err != nil {
		t.Fatalf("%s: %v", sh.Name(), err)
	}
	cfg := paged.Config[int, int64]{Codec: txn.NewIntCodec(), Weightless: !weighted}
	if weighted {
		cfg.WeightCodec = txn.NewInt64WeightCodec()
	}
	g, err := paged.OpenInMemory(ctx, cfg, &paged.Options{WeightCopy: wc, PageCacheBytes: 4 << 20})
	if err != nil {
		t.Fatalf("OpenInMemory: %v", err)
	}
	t.Cleanup(func() {
		if err := g.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	adj := lg.AdjList()
	m := adj.Mapper()
	err = g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		ids := map[graph.NodeID]uint64{}
		var werr error
		m.Walk(func(id graph.NodeID, k int) bool {
			var labels []string
			if k%2 == 0 {
				labels = append(labels, "Even")
			}
			if k%3 == 0 {
				labels = append(labels, "Three")
			}
			sid, _, err := tx.CreateKeyedNode(ctx, k, labels, nil)
			if err != nil {
				werr = err
				return false
			}
			ids[id] = sid
			return true
		})
		if werr != nil {
			return werr
		}
		i := 0
		for id := range ids {
			nb, ws := adj.LoadEntry(id)
			for j, d := range nb {
				var w int64
				if weighted && ws != nil {
					w = ws[j]
				}
				typ := "A"
				if i%2 == 1 {
					typ = "B"
				}
				i++
				if _, err := tx.CreateRel(ctx, ids[id], ids[d], typ, w, nil); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	s := g.BeginRead()
	t.Cleanup(func() { g.EndRead(s) })
	v := g.PagedView(s).(*paged.ReadView[int, int64])
	return identityStore{g: g, snap: v.PagedSnapshot()}
}

// tokens returns the record token ids of names (lpg id + 1), or an id no
// record carries for a name never interned.
func (st identityStore) tokens(t *testing.T, rel bool, names []string) []uint32 {
	t.Helper()
	var out []uint32
	for _, n := range names {
		var id lpg.LabelID
		var ok bool
		var err error
		if rel {
			id, ok, err = st.g.TokenIDs().RelType(context.Background(), n)
		} else {
			id, ok, err = st.g.TokenIDs().Label(context.Background(), n)
		}
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			out = append(out, 1<<30)
			continue
		}
		out = append(out, uint32(id)+1)
	}
	return out
}

// identityPair exports st through ExportFromStore and through
// WriteToFile(storecsr.Build) with the same snapshot and filter, and fails t
// unless the two files and headers are byte-identical.
func identityPair[W any](t *testing.T, st identityStore, labels, types []uint32,
	exportDec WeightDecoder[W], buildDec storecsr.WeightDecoder[W]) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	pe, pw := filepath.Join(dir, "export.csr"), filepath.Join(dir, "write.csr")
	he, err := ExportFromStore(ctx, pe, &StoreExport[W]{
		Kernel: st.g.Kernel(), Snapshot: st.snap, Weights: st.g.WeightEncoding(),
		Decoder: exportDec, Labels: labels, Types: types,
	})
	if err != nil {
		t.Fatalf("ExportFromStore: %v", err)
	}
	b, err := memtrack.NewBudget(0, 0)
	if err != nil {
		t.Fatal(err)
	}
	acct, err := b.Account("identity")
	if err != nil {
		t.Fatal(err)
	}
	c, err := storecsr.Build(ctx, storecsr.Source[W]{Kernel: st.g.Kernel(), Snapshot: st.snap, Decode: buildDec},
		storecsr.Filter{Labels: labels, Types: types}, acct)
	if err != nil {
		t.Fatalf("storecsr.Build: %v", err)
	}
	defer c.Release()
	hw, err := WriteToFile(pw, c)
	if err != nil {
		t.Fatalf("WriteToFile: %v", err)
	}
	if he != hw {
		t.Fatalf("headers differ:\nexport %+v\nwrite  %+v", he, hw)
	}
	be, err := os.ReadFile(filepath.Clean(pe))
	if err != nil {
		t.Fatal(err)
	}
	bw, err := os.ReadFile(filepath.Clean(pw))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(be, bw) {
		t.Fatalf("files differ: export %d bytes, write %d bytes", len(be), len(bw))
	}
}

// TestExportFromStoreIdentity proves ExportFromStore is byte-identical to
// WriteToFile of the storecsr.Build projection of the same snapshot and
// filter, across shapes (multigraph, self-loops, a run above the ordering
// cutoffs, negative weights, empty), weight modes (D18 copy, record weights,
// weightless store, weighted store projected without weights) and label/type
// filters.
func TestExportFromStoreIdentity(t *testing.T) {
	shapes := []shapegen.Shape[int, int64]{
		shapegen.EmptyGraph(),
		shapegen.ParallelDigon(3),
		shapegen.UniversalSelfLoops(4, true),
		shapegen.Star(300, true),
		shapegen.ErdosRenyiNM(40, 160, 11),
		shapegen.NegativeWeightAcyclic(12, 50, 3),
	}
	filters := []struct {
		name          string
		labels, types []string
	}{
		{name: "none"},
		{name: "label-even", labels: []string{"Even"}},
		{name: "type-A", types: []string{"A"}},
		{name: "label-three-type-B", labels: []string{"Three"}, types: []string{"B"}},
		{name: "unknown", labels: []string{"Missing"}},
	}
	int64Dec := txn.NewInt64WeightCodec()
	buildDec := func(b []byte) (int64, error) { w, _, err := int64Dec.Decode(b); return w, err }
	for _, sh := range shapes {
		for _, mode := range []struct {
			name     string
			weighted bool
			wc       record.WeightCopy
		}{
			{"copy", true, record.WeightCopyDefault},
			{"nocopy", true, record.WeightCopyOff},
			{"weightless", false, record.WeightCopyDefault},
		} {
			st := openIdentityStore(t, sh, mode.weighted, mode.wc)
			for _, f := range filters {
				t.Run(sh.Name()+"/"+mode.name+"/"+f.name, func(t *testing.T) {
					labels := st.tokens(t, false, f.labels)
					types := st.tokens(t, true, f.types)
					if mode.weighted {
						identityPair(t, st, labels, types, WeightDecoder[int64](int64Dec), buildDec)
					}
					identityPair[struct{}](t, st, labels, types, nil, nil)
				})
			}
		}
	}
}
