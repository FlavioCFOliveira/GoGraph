package snapshot

// edge_props_frozen_test.go — a snapshot written from frozen edge-property
// blocks is byte-identical to one written from the write form (rmp #3361).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// frozenFixtureValue returns the i-th value of a kind cycle covering every
// edge-property column encoding.
func frozenFixtureValue(i int) lpg.PropertyValue {
	switch i % 7 {
	case 0:
		return lpg.Int64Value(int64(i) - 50)
	case 1:
		return lpg.Float64Value(float64(i) / 3)
	case 2:
		return lpg.BoolValue(i%2 == 0)
	case 3:
		return lpg.TemporalValue(lpg.Temporal{Kind: lpg.TemporalDate, Days: int64(19000 + i)})
	case 4:
		return lpg.StringValue(strings.Repeat("s", i%5) + strconv.Itoa(i))
	case 5:
		return lpg.ListValue([]lpg.PropertyValue{lpg.Int64Value(int64(i)), lpg.StringValue("x")})
	default:
		return lpg.BytesValue([]byte{byte(i), 0, byte(i >> 8)})
	}
}

// readSnapshotFiles returns every file of a snapshot directory. The manifest is
// returned as its decoded fields without the creation timestamp, so two writes
// of one state compare equal; its checksums of the other files stay compared.
func readSnapshotFiles(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string][]byte, len(ents))
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(dir, e.Name())) //nolint:gosec // G304: a file this test wrote under t.TempDir
		if err != nil {
			t.Fatal(err)
		}
		if e.Name() == "manifest.json" {
			m, err := ReadManifestFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatal(err)
			}
			m.CreatedAt = time.Time{}
			if b, err = json.Marshal(m); err != nil {
				t.Fatal(err)
			}
		}
		out[e.Name()] = b
	}
	return out
}

// TestSnapshot_FrozenEdgePropsByteIdentical writes one graph twice: first with
// its edge-property blocks in the write form, then after the adjacency freeze
// pass turned them into frozen blocks. Every file must be byte-identical, and
// the snapshot must restore every property.
func TestSnapshot_FrozenEdgePropsByteIdentical(t *testing.T) {
	t.Parallel()
	g := lpg.New[string, int64](adjlist.Config{})
	// A hub with a dense column per kind, sparse columns, nulls and parallel
	// handle-less slots; small sources with handled relationships.
	for i := range 40 {
		dst := "d" + strconv.Itoa(i%13)
		addHandlelessEdge(t, g, "hub", dst, int64(i))
		if err := g.SetEdgeProperty("hub", dst, "k"+strconv.Itoa(i%7), frozenFixtureValue(i)); err != nil {
			t.Fatal(err)
		}
		if i%3 == 0 {
			if err := g.SetEdgeProperty("hub", dst, "dense", lpg.StringValue("v"+strconv.Itoa(i))); err != nil {
				t.Fatal(err)
			}
		}
	}
	for i := range 30 {
		src := "s" + strconv.Itoa(i%4)
		dst := "t" + strconv.Itoa(i%5)
		h, err := g.AddEdgeH(src, dst, int64(i))
		if err != nil {
			t.Fatal(err)
		}
		for k := range i % 3 {
			if err := g.SetEdgePropertyByHandle(src, dst, h, "h"+strconv.Itoa(k), frozenFixtureValue(i+k)); err != nil {
				t.Fatal(err)
			}
		}
	}
	pairs := func(gr *lpg.Graph[string, int64]) map[string]map[string]lpg.PropertyValue {
		out := map[string]map[string]lpg.PropertyValue{}
		for _, src := range []string{"hub", "s0", "s1", "s2", "s3"} {
			for _, p := range []string{"d", "t"} {
				for j := range 13 {
					dst := p + strconv.Itoa(j)
					if m := gr.EdgeProperties(src, dst); len(m) > 0 {
						out[src+">"+dst] = m
					}
				}
			}
		}
		return out
	}
	want := pairs(g)

	root := t.TempDir()
	hot := filepath.Join(root, "hot")
	if err := WriteSnapshotFull(hot, csr.BuildFromAdjList(g.AdjList()), g); err != nil {
		t.Fatal(err)
	}
	g.AdjList().Compact(context.Background())
	frozen := 0
	for id := range uint64(g.AdjList().MaxNodeID()) {
		if strings.Contains(fmt.Sprintf("%T", g.AdjList().LoadEntryAux(graph.NodeID(id))), "edgePropFrozen") {
			frozen++
		}
	}
	if frozen != 5 {
		t.Fatalf("%d frozen blocks after Compact, want 5 (hub, s0..s3)", frozen)
	}
	cold := filepath.Join(root, "frozen")
	if err := WriteSnapshotFull(cold, csr.BuildFromAdjList(g.AdjList()), g); err != nil {
		t.Fatal(err)
	}
	a, b := readSnapshotFiles(t, hot), readSnapshotFiles(t, cold)
	if len(a) != len(b) {
		t.Fatalf("file sets differ: %d vs %d files", len(a), len(b))
	}
	for name, x := range a {
		if !bytes.Equal(x, b[name]) {
			t.Errorf("%s differs between the write-form and the frozen snapshot", name)
		}
	}

	ls, err := LoadSnapshotFull(cold)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := restoreFull(t, &ls)
	if err != nil {
		t.Fatal(err)
	}
	if got := pairs(restored); !reflect.DeepEqual(got, want) {
		t.Fatalf("restored edge properties differ:\n got %v\nwant %v", got, want)
	}
}
