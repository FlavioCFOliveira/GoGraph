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
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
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
	// 64 node records and no edge record: both slots of every pair carry a
	// stable handle, and since manifest version 6 (rmp #3138) a handled slot's
	// properties are stored once, in its edgehandles.bin record, so
	// properties.bin carries no per-pair edge record for them.
	if res.SnapshotProperties != 64 {
		t.Errorf("SnapshotProperties = %d, want 64 (64 node records, no per-pair edge record)", res.SnapshotProperties)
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

// TestRecovery_StreamedRestore_MissingComponentIsSnapshotOpenFailure pins rmp
// #3143 F5: a component the manifest lists but that is missing fails the open as
// a snapshot-open failure — the wording the materialising loader gave — with
// the underlying fs.ErrNotExist in the chain and the empty diagnostic graph.
func TestRecovery_StreamedRestore_MissingComponentIsSnapshotOpenFailure(t *testing.T) {
	t.Parallel()
	for _, file := range []string{snapshot.PropertiesFile, snapshot.EdgeHandlesFile} {
		t.Run(file, func(t *testing.T) {
			t.Parallel()
			dir, _ := streamStore(t)
			if err := os.Remove(filepath.Join(dir, "snapshot", file)); err != nil {
				t.Fatal(err)
			}
			res, err := openStreamStore(dir)
			if err == nil || !strings.HasPrefix(err.Error(), "recovery: snapshot open: ") || !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("Open error = %v, want a \"recovery: snapshot open: \" failure wrapping fs.ErrNotExist", err)
			}
			if n := res.Graph.LiveOrder(); n != 0 {
				t.Fatalf("Open returned a graph of %d nodes with the error, want the empty diagnostic graph", n)
			}
		})
	}
}

// TestRecovery_StreamedRestore_CorruptComponentFailsOpen_NonSelfSufficient is
// the int64-key variant of TestRecovery_StreamedRestore_CorruptComponentFailsOpen
// for the mapper-less path (rmp #3143 F3): without a mapper codec the snapshot
// is not self-sufficient, so recovery replays the WAL first and only then
// streams properties.bin. A damaged last byte, found only by the checksum after
// every record was applied, must still fail the open with ErrCorrupted and the
// empty diagnostic graph.
func TestRecovery_StreamedRestore_CorruptComponentFailsOpen_NonSelfSufficient(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	walPath := filepath.Join(dir, "wal")
	w, err := wal.Open(walPath)
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	g := lpg.New[int64, int64](adjlist.Config{})
	opts := txn.Options[int64, int64]{Codec: txn.NewInt64Codec(), WeightCodec: txn.NewInt64WeightCodec()}
	store := txn.NewStoreWithOptions[int64, int64](g, w, opts)
	tx := store.Begin()
	for i := int64(1); i <= 16; i++ {
		mustTx(t, tx.AddEdge(i, i+1, i))
		mustTx(t, tx.SetNodeProperty(i, "weight", lpg.Int64Value(i*10)))
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}
	// The no-codec writer emits no mapper.bin for int64 keys: the snapshot is
	// not self-sufficient and the WAL is kept, which is the path under test.
	if err := snapshot.WriteSnapshotFull(filepath.Join(dir, "snapshot"), csr.BuildFromAdjList(g.AdjList()), g); err != nil {
		t.Fatalf("WriteSnapshotFull: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("wal.Close: %v", err)
	}
	ropts := Options[int64, int64]{Codec: txn.NewInt64Codec(), WeightCodec: txn.NewInt64WeightCodec()}

	// Control: the intact store opens on the mapper-less path.
	res, err := Open[int64, int64](dir, ropts)
	if err != nil {
		t.Fatalf("intact Open: %v", err)
	}
	if !res.SnapshotHit || res.SnapshotSelfSufficient || res.SnapshotProperties == 0 {
		t.Fatalf("SnapshotHit=%v SnapshotSelfSufficient=%v SnapshotProperties=%d, want true, false, >0",
			res.SnapshotHit, res.SnapshotSelfSufficient, res.SnapshotProperties)
	}

	path := filepath.Join(dir, "snapshot", snapshot.PropertiesFile)
	b, err := os.ReadFile(path) //nolint:gosec // G304: path under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)-1] ^= 0xff
	if err := os.WriteFile(path, b, 0o600); err != nil { //nolint:gosec // G703: path under t.TempDir
		t.Fatal(err)
	}
	res, err = Open[int64, int64](dir, ropts)
	if !errors.Is(err, snapshot.ErrCorrupted) {
		t.Fatalf("Open error = %v, want snapshot.ErrCorrupted", err)
	}
	if n := res.Graph.LiveOrder(); n != 0 {
		t.Fatalf("Open returned a graph of %d nodes with the error, want the empty diagnostic graph", n)
	}
}
