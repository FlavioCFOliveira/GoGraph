package sim

// diskfs_snapstream_test.go — the record-at-a-time snapshot readers of
// internal/snapstream (rmp #3463) run through store/snapshot's filesystem seam
// on the simulator's in-memory disk (tested by rmp #3500): they return the
// records the materialising loader returns from the same disk, and a byte
// damaged on that disk ends the stream in snapshot.ErrCorrupted.
//
// Layer: short.

import (
	"errors"
	"io"
	"os"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/snapstream"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
)

// simStreamCSR drains the CSR stream of src.
func simStreamCSR(src snapstream.Source) ([]snapstream.CSREdge, error) {
	r, err := src.CSR()
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	buf := make([]snapstream.CSREdge, 3)
	var out []snapstream.CSREdge
	for {
		n, err := r.Read(buf)
		for _, e := range buf[:n] {
			e.Weight = slices.Clone(e.Weight)
			out = append(out, e)
		}
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
	}
}

func TestDiskFS_SnapstreamReadersOnSimDisk(t *testing.T) {
	disk := NewSimDisk(NewSeed(11), 0)
	simStreamSnapshot(t, disk, "snap")
	fsys := simSnapshotFS{disk: disk}

	ls, err := snapshot.LoadSnapshotFullFS(fsys, "snap")
	if err != nil {
		t.Fatalf("LoadSnapshotFullFS: %v", err)
	}
	src, err := snapstream.OpenFS(fsys, "snap")
	if err != nil {
		t.Fatalf("snapstream.OpenFS: %v", err)
	}

	t.Run("csr", func(t *testing.T) {
		got, err := simStreamCSR(src)
		if err != nil {
			t.Fatal(err)
		}
		rb := ls.CSR
		var want []snapstream.CSREdge
		for s := 0; s+1 < len(rb.Vertices); s++ {
			for k := rb.Vertices[s]; k < rb.Vertices[s+1]; k++ {
				want = append(want, snapstream.CSREdge{
					Src: graph.NodeID(s),
					Dst: rb.Edges[k], Handle: rb.Handles[k], Slot: k,
					Weight: rb.WeightBytes[k*uint64(rb.WeightSize) : (k+1)*uint64(rb.WeightSize)],
				})
			}
		}
		if len(want) == 0 || !slices.EqualFunc(got, want, func(a, b snapstream.CSREdge) bool {
			return a.Src == b.Src && a.Dst == b.Dst && a.Handle == b.Handle && a.Slot == b.Slot && slices.Equal(a.Weight, b.Weight)
		}) {
			t.Fatalf("stream %v\nloader %v", got, want)
		}
	})

	t.Run("mapper", func(t *testing.T) {
		r, err := src.Mapper()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = r.Close() }()
		buf := make([]snapstream.MapperRecord, 2)
		var got []snapshot.MapperPair
		for {
			n, err := r.Read(buf)
			for _, rec := range buf[:n] {
				got = append(got, snapshot.MapperPair{ID: rec.ID, Key: string(rec.Key)})
			}
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if len(got) == 0 || !slices.Equal(got, ls.Mapper.Pairs) {
			t.Fatalf("stream %v\nloader %v", got, ls.Mapper.Pairs)
		}
	})

	t.Run("damaged", func(t *testing.T) {
		path := "snap/" + snapshot.CSRFile
		b, err := disk.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		b[len(b)-1] ^= 0xff // the last handle byte: found only by the checksum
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
		if _, err := simStreamCSR(src); !errors.Is(err, snapshot.ErrCorrupted) {
			t.Fatalf("damaged csr.bin streamed with err = %v, want snapshot.ErrCorrupted", err)
		}
	})
}
