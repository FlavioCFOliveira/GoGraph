package recovery

// snapshot_stream_test.go — recovery over the streamed restore of
// properties.bin and edgehandles.bin (rmp #3134): a damaged component, found
// only after its records were applied, must fail the open with no partial graph
// returned.
//
// Layer: short.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// streamStore writes a self-sufficient store (snapshot, empty WAL) whose graph
// carries node, per-pair edge and per-handle edge properties, and returns its
// directory and the handle of the parallel edge n07->n08.
func streamStore(t *testing.T) (string, uint64) {
	t.Helper()
	dir := t.TempDir()
	w := openSingleFileWAL(t, filepath.Join(dir, "wal"))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	g := lpg.New[string, int64](adjlist.Config{})
	var h07 uint64
	for i := range 64 {
		src, dst := fmt.Sprintf("n%02d", i), fmt.Sprintf("n%02d", (i+1)%64)
		if err := g.AddEdge(src, dst, 1); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeProperty(src, "name", lpg.StringValue(src)); err != nil {
			t.Fatal(err)
		}
		if err := g.SetEdgeProperty(src, dst, "since", lpg.Int64Value(int64(i))); err != nil {
			t.Fatal(err)
		}
		h, err := g.AddEdgeH(src, dst, 1)
		if err != nil {
			t.Fatal(err)
		}
		if i == 7 {
			h07 = h
		}
		if err := g.SetEdgeLabelByHandle(src, dst, h, "R"); err != nil {
			t.Fatal(err)
		}
		if err := g.SetEdgePropertyByHandle(src, dst, h, "k", lpg.StringValue(src+dst)); err != nil {
			t.Fatal(err)
		}
	}
	if err := snapshot.WriteSnapshotFull(filepath.Join(dir, "snapshot"), csr.BuildFromAdjList(g.AdjList()), g); err != nil {
		t.Fatalf("WriteSnapshotFull: %v", err)
	}
	return dir, h07
}

func openStreamStore(dir string) (Result[string, int64], error) {
	return Open[string, int64](dir, Options[string, int64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewInt64WeightCodec(),
	})
}

// TestRecovery_StreamedRestore_RoundTrip opens the store and checks every
// streamed record kind came back.
func TestRecovery_StreamedRestore_RoundTrip(t *testing.T) {
	t.Parallel()
	dir, h07 := streamStore(t)
	res, err := openStreamStore(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	g := res.Graph
	if res.SnapshotProperties != 128 {
		t.Errorf("SnapshotProperties = %d, want 128 (64 node + 64 per-pair edge records)", res.SnapshotProperties)
	}
	if v, ok := g.GetNodeProperty("n07", "name"); !ok {
		t.Error("n07.name missing")
	} else if s, _ := v.String(); s != "n07" {
		t.Errorf("n07.name = %q", s)
	}
	if v, ok := g.GetEdgeProperty("n07", "n08", "since"); !ok {
		t.Error("edge(n07,n08).since missing")
	} else if i, _ := v.Int64(); i != 7 {
		t.Errorf("edge(n07,n08).since = %d", i)
	}
	if v, ok := g.EdgePropertiesByHandle("n07", "n08", h07)["k"]; !ok {
		t.Error("per-handle property k missing on edge(n07,n08)")
	} else if s, _ := v.String(); s != "n07n08" {
		t.Errorf("per-handle property k = %q, want n07n08", s)
	}
	if got := g.EdgeLabelsByHandle("n07", "n08", h07); len(got) != 1 || got[0] != "R" {
		t.Errorf("per-handle type = %v, want [R]", got)
	}
}

// TestRecovery_StreamedRestore_CorruptComponentFailsOpen damages the last byte
// of each streamed component — a value byte, so every record decodes and is
// applied before the checksum finds it — and requires the open to fail with
// snapshot.ErrCorrupted and return the empty diagnostic graph, never the
// partially restored one.
func TestRecovery_StreamedRestore_CorruptComponentFailsOpen(t *testing.T) {
	t.Parallel()
	for _, file := range []string{snapshot.PropertiesFile, snapshot.EdgeHandlesFile} {
		t.Run(file, func(t *testing.T) {
			t.Parallel()
			dir, _ := streamStore(t)
			path := filepath.Join(dir, "snapshot", file)
			b, err := os.ReadFile(path) //nolint:gosec // G304: path under t.TempDir
			if err != nil {
				t.Fatal(err)
			}
			b[len(b)-1] ^= 0xff
			if err := os.WriteFile(path, b, 0o600); err != nil { //nolint:gosec // G703: path under t.TempDir
				t.Fatal(err)
			}
			res, err := openStreamStore(dir)
			if !errors.Is(err, snapshot.ErrCorrupted) {
				t.Fatalf("Open error = %v, want snapshot.ErrCorrupted", err)
			}
			if n := res.Graph.LiveOrder(); n != 0 {
				t.Fatalf("Open returned a graph of %d nodes with the error, want the empty diagnostic graph", n)
			}
		})
	}
}
