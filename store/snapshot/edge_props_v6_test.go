package snapshot

// edge_props_v6_test.go — the version-6 snapshot stores each edge property once
// (rmp #3138, condition C3 of docs/design-edge-property-dedup-2026-11.md).

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestSnapshotV6_StoresEachEdgePropertyOnce writes a graph whose pair a -> b
// holds a handle-less slot {y:2} and a handled relationship {x:1}, and whose
// pair a -> c holds a handled relationship {z:3}. A version-6 snapshot must
// carry each value once: y as the one properties.bin edge record (the
// handle-less slot's coalesce), x and z only in edgehandles.bin. Restored, every
// slot must hold exactly its own properties: the slot the CSR apply re-stamped
// with a fresh handle receives y, the handled relationship keeps x alone.
func TestSnapshotV6_StoresEachEdgePropertyOnce(t *testing.T) {
	t.Parallel()
	g := lpg.New[string, int64](adjlist.Config{})
	addHandlelessEdge(t, g, "a", "b", 1)
	if err := g.SetEdgeProperty("a", "b", "y", lpg.Int64Value(2)); err != nil {
		t.Fatal(err)
	}
	hx, err := g.AddEdgeH("a", "b", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.SetEdgePropertyByHandle("a", "b", hx, "x", lpg.Int64Value(1)); err != nil {
		t.Fatal(err)
	}
	hz, err := g.AddEdgeH("a", "c", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := g.SetEdgePropertyByHandle("a", "c", hz, "z", lpg.Int64Value(3)); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(t.TempDir(), "snap")
	if err := WriteSnapshotFull(dir, csr.BuildFromAdjList(g.AdjList()), g); err != nil {
		t.Fatal(err)
	}
	ls, err := LoadSnapshotFull(dir)
	if err != nil {
		t.Fatal(err)
	}
	if ls.Manifest.Version != ManifestVersionSlotProps {
		t.Fatalf("manifest version = %d, want %d", ls.Manifest.Version, ManifestVersionSlotProps)
	}
	recs := make([]string, 0, len(ls.Properties.EdgeProperties))
	for _, e := range ls.Properties.EdgeProperties {
		recs = append(recs, ls.Properties.Keys[e.KeyIdx])
	}
	if !reflect.DeepEqual(recs, []string{"y"}) {
		t.Fatalf("properties.bin edge records name %v, want only y (handled slots' properties belong to edgehandles.bin)", recs)
	}
	byHandle := map[uint64]map[string]lpg.PropertyValue{}
	for _, r := range ls.EdgeHandles.Records {
		byHandle[r.Handle] = r.Properties
	}
	want := map[uint64]map[string]lpg.PropertyValue{
		hx: {"x": lpg.Int64Value(1)},
		hz: {"z": lpg.Int64Value(3)},
	}
	if !reflect.DeepEqual(byHandle, want) {
		t.Fatalf("edgehandles.bin = %v, want %v", byHandle, want)
	}

	restored, err := restoreFull(t, &ls)
	if err != nil {
		t.Fatal(err)
	}
	hs := restored.AppendEdgeHandles("a", "b", nil)
	if len(hs) != 2 {
		t.Fatalf("a -> b handles = %v, want 2 relationships", hs)
	}
	for _, h := range hs {
		got := restored.EdgePropertiesByHandle("a", "b", h)
		w := map[string]lpg.PropertyValue{"y": lpg.Int64Value(2)}
		if h == hx {
			w = map[string]lpg.PropertyValue{"x": lpg.Int64Value(1)}
		}
		if !reflect.DeepEqual(got, w) {
			t.Errorf("a -> b relationship %d = %v, want %v", h, got, w)
		}
	}
	if got := restored.EdgePropertiesByHandle("a", "c", hz); !reflect.DeepEqual(got, want[hz]) {
		t.Errorf("a -> c relationship %d = %v, want %v", hz, got, want[hz])
	}
}

// restoreFull rebuilds a graph from ls through the materialised appliers, in
// recovery's order: mapper, CSR, labels, properties, edge handles.
func restoreFull(t *testing.T, ls *LoadedSnapshot) (*lpg.Graph[string, int64], error) {
	t.Helper()
	g := lpg.New[string, int64](adjlist.Config{})
	if err := ApplyMapperToGraph(g, ls.Mapper); err != nil {
		return nil, err
	}
	if err := ApplyCSRToGraph(g, &ls.CSR); err != nil {
		return nil, err
	}
	if err := ApplyLabelsToGraph(g, ls.Labels); err != nil {
		return nil, err
	}
	if err := ApplyPropertiesToGraph(g, ls.Properties); err != nil {
		return nil, err
	}
	if err := ApplyEdgeHandlesToGraph(g, ls.EdgeHandles); err != nil {
		return nil, err
	}
	return g, nil
}
