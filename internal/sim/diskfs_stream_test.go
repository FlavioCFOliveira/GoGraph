package sim

// diskfs_stream_test.go — the simulator loads and verifies snapshots through
// the streamed reader production uses (rmp #3140, #3139).
//
// Layer: short.

import (
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/snaprestore"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
)

// simStreamSnapshot publishes, on disk, a snapshot of a small graph carrying
// node, per-pair edge and per-handle edge properties, and returns the handle of
// the parallel edge n0->n1.
func simStreamSnapshot(t *testing.T, disk *SimDisk, dir string) uint64 {
	t.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	var h01 uint64
	for i := range 8 {
		src, dst := nodeKey(i), nodeKey((i+1)%8)
		if err := g.AddEdge(src, dst, 1); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeProperty(src, "name", lpg.StringValue(src)); err != nil {
			t.Fatal(err)
		}
		if err := g.SetEdgeProperty(src, dst, "w", lpg.Int64Value(int64(i))); err != nil {
			t.Fatal(err)
		}
		h, err := g.AddEdgeH(src, dst, 1)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			h01 = h
		}
		if err := g.SetEdgePropertyByHandle(src, dst, h, "k", lpg.StringValue("v"+src)); err != nil {
			t.Fatal(err)
		}
	}
	capt, err := snapshot.CaptureGraph[string, float64](g, csr.BuildFromAdjList(g.AdjList()), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := snapshot.WriteCaptureFS(simSnapshotFS{disk: disk}, dir, capt, nil, nil); err != nil {
		t.Fatalf("WriteCaptureFS: %v", err)
	}
	return h01
}

// TestDiskFS_RecoveryLoadsSnapshotStreamed pins rmp #3140: the simulated
// recovery's snapshot load is the streamed one. It leaves properties.bin and
// edgehandles.bin unread (the materialising loader filled both readbacks), and
// the restore that follows streams them off the in-memory disk into a graph
// that carries every property.
func TestDiskFS_RecoveryLoadsSnapshotStreamed(t *testing.T) {
	disk := NewSimDisk(NewSeed(3), 0)
	h01 := simStreamSnapshot(t, disk, "snap")

	ls, err := simRecoveryFS{disk: disk}.LoadSnapshot("snap")
	if err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	if n := len(ls.Properties.NodeProperties) + len(ls.Properties.EdgeProperties) + len(ls.EdgeHandles.Records); n != 0 {
		t.Fatalf("simulated recovery materialised %d property/edge-handle records: it must load through the streamed reader", n)
	}

	g := lpg.New[string, float64](adjlist.Config{})
	if err := snapshot.ApplyMapperToGraph(g, ls.Mapper); err != nil {
		t.Fatal(err)
	}
	if err := snapshot.ApplyCSRToGraph(g, &ls.CSR); err != nil {
		t.Fatal(err)
	}
	n, err := snaprestore.RestoreProperties(g, &ls, snaprestore.PropertyRestoreOptions{HandlelessEdges: ls.Manifest.Version >= snapshot.ManifestVersionSlotProps, MintedAbove: slices.Max(append([]uint64{0}, ls.CSR.Handles...))})
	if err != nil {
		t.Fatalf("RestoreProperties: %v", err)
	}
	// 8 node records and no edge record: both slots of every pair carry a
	// stable handle, and since manifest version 6 (rmp #3138) a handled slot's
	// properties (w on the first slot, k on the second) are stored once, in its
	// edgehandles.bin record, which the restore below streams.
	if n != 8 {
		t.Errorf("streamed %d property records, want 8 (8 node records, no per-pair edge record)", n)
	}
	if _, err := snaprestore.RestoreEdgeHandles(g, &ls, snaprestore.EdgeHandleRestoreOptions{}); err != nil {
		t.Fatalf("RestoreEdgeHandles: %v", err)
	}
	if v, ok := g.GetNodeProperty(nodeKey(3), "name"); !ok {
		t.Error("node property missing after the streamed restore")
	} else if s, _ := v.String(); s != nodeKey(3) {
		t.Errorf("node property = %q", s)
	}
	if v, ok := g.GetEdgeProperty(nodeKey(3), nodeKey(4), "w"); !ok {
		t.Error("per-pair edge property missing after the streamed restore")
	} else if i, _ := v.Int64(); i != 3 {
		t.Errorf("per-pair edge property = %d", i)
	}
	if v, ok := g.EdgePropertiesByHandle(nodeKey(0), nodeKey(1), h01)["k"]; !ok {
		t.Error("per-handle edge property missing after the streamed restore")
	} else if s, _ := v.String(); s != "v"+nodeKey(0) {
		t.Errorf("per-handle edge property = %q", s)
	}
}

// TestDiskFS_CheckpointVerifyStreamedRejectsCorruption pins the simulator's
// mirror of the checkpoint verification (rmp #3139): it accepts the published
// snapshot, and refuses it with snapshot.ErrCorrupted once the last byte of a
// streamed component — a value byte, found only by the whole-file checksum — is
// damaged on the in-memory disk.
func TestDiskFS_CheckpointVerifyStreamedRejectsCorruption(t *testing.T) {
	for _, file := range []string{snapshot.PropertiesFile, snapshot.EdgeHandlesFile} {
		t.Run(file, func(t *testing.T) {
			disk := NewSimDisk(NewSeed(4), 0)
			simStreamSnapshot(t, disk, "snap")
			backend := simCheckpointBackend[string, float64]{disk: disk}
			if err := backend.VerifySnapshotReadable("snap", nil); err != nil {
				t.Fatalf("intact snapshot refused: %v", err)
			}
			path := "snap/" + file
			b, err := disk.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			b[len(b)-1] ^= 0xff
			f, err := disk.OpenFile(path, os.O_WRONLY|os.O_TRUNC)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(b); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			if err := backend.VerifySnapshotReadable("snap", nil); !errors.Is(err, snapshot.ErrCorrupted) {
				t.Fatalf("damaged %s: verification error = %v, want snapshot.ErrCorrupted", file, err)
			}
		})
	}
}
