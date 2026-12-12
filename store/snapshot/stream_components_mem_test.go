package snapshot

// stream_components_mem_test.go — the streaming component readers' memory is
// independent of the component's size (rmp #3463, tested by rmp #3500): the
// bytes a reader allocates to stream a component 16 times larger are the bytes
// it allocates for the 1x component.
//
// Layer: short. Not parallel: allocation is measured process-wide, so each
// test runs before the package's parallel tests are released.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/internal/snapstream"
)

// runtimeMem is a sample of the process's cumulative allocation.
type runtimeMem struct{ total, mallocs uint64 }

func (r *runtimeMem) read() {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	r.total, r.mallocs = ms.TotalAlloc, ms.Mallocs
}

// scScaled returns an scMemFS snapshot whose four streamed components are
// scale times a base size chosen so every buffered region of the 1x component
// already exceeds restoreReadBuffer: the reader's buffers are at their cap in
// both runs, and only a structure sized by the component could differ.
func scScaled(t testing.TB, scale int) *scMemFS {
	t.Helper()
	le := binary.LittleEndian
	// csr.bin: one edge per source (so the vertex-offsets region is as large
	// as the edge region), dense 8-byte weights, handles.
	nE := 40_000 * scale
	nS := nE
	c := make([]byte, 0, csrHeaderSize+8*(nS+1)+8*nE*3+1)
	c = le.AppendUint64(c, uint64(nS+1))
	c = le.AppendUint64(c, uint64(nE))
	c = append(c, 1, 8)
	for s := range nS + 1 {
		c = le.AppendUint64(c, uint64(s))
	}
	for k := range nE {
		c = le.AppendUint64(c, uint64((k*7)%nS))
	}
	for k := range nE {
		c = le.AppendUint64(c, uint64(k))
	}
	c = append(c, 1)
	for k := range nE {
		c = le.AppendUint64(c, uint64(k+1))
	}
	// mapper.bin: 16-byte keys.
	nP := 20_000 * scale
	mp := le.AppendUint64(le.AppendUint16(le.AppendUint32(nil, mapperMagic), mapperFormatVersionCodec), uint64(nP))
	for i := range nP {
		mp = le.AppendUint64(mp, uint64(i))
		mp = le.AppendUint32(mp, 16)
		mp = append(mp, fmt.Sprintf("key-%012d", i)...)
	}
	// labels.bin: three strings, per-slot edge records.
	nN, nL := 30_000*scale, 15_000*scale
	lb := le.AppendUint64(le.AppendUint32(le.AppendUint32(nil, labelsMagic), labelsFormatVersion), 3)
	for _, s := range []string{"Person", "Admin", "KNOWS"} {
		lb = append(le.AppendUint32(lb, uint32(len(s))), s...)
	}
	lb = le.AppendUint64(lb, uint64(nN))
	for i := range nN {
		lb = le.AppendUint32(le.AppendUint64(lb, uint64(i)), uint32(i%2))
	}
	lb = le.AppendUint64(lb, uint64(nL))
	for i := range nL {
		lb = le.AppendUint64(lb, uint64(i))
		lb = le.AppendUint64(lb, uint64(i+1))
		lb = le.AppendUint32(lb, 0)
		lb = le.AppendUint32(lb, 2)
	}
	ids := make([]graph.NodeID, 40_000*scale)
	for i := range ids {
		ids[i] = graph.NodeID(2 * i)
	}
	return scRawSnapshot(t, map[string][]byte{
		CSRFile: c, MapperFile: mp, LabelsFile: lb, TombstonesFile: mustTombstones(t, ids),
	})
}

// scStreamAlloc opens component comp of src, drains it in batches of 256 into
// buffers allocated beforehand, closes it, and returns the bytes allocated in
// between and the records read.
func scStreamAlloc(t *testing.T, src snapstream.Source, comp string) (alloc uint64, records int) {
	t.Helper()
	csrBuf := make([]snapstream.CSREdge, 256)
	mapBuf := make([]snapstream.MapperRecord, 256)
	nodeBuf := make([]snapstream.NodeLabel, 256)
	edgeBuf := make([]snapstream.EdgeLabel, 256)
	idBuf := make([]graph.NodeID, 256)
	var before, after runtimeMem
	before.read()
	var err error
	switch comp {
	case CSRFile:
		var r snapstream.CSRReader
		if r, err = src.CSR(); err == nil {
			records, err = scDrain(r.Read, csrBuf)
			_ = r.Close()
		}
	case MapperFile:
		var r snapstream.MapperReader
		if r, err = src.Mapper(); err == nil {
			records, err = scDrain(r.Read, mapBuf)
			_ = r.Close()
		}
	case LabelsFile:
		var r snapstream.LabelsReader
		if r, err = src.Labels(); err == nil {
			var n int
			if n, err = scDrain(r.ReadNodes, nodeBuf); err == nil {
				records, err = scDrain(r.ReadEdges, edgeBuf)
				records += n
			}
			_ = r.Close()
		}
	case TombstonesFile:
		var r snapstream.TombstoneReader
		if r, err = src.Tombstones(); err == nil {
			records, err = scDrain(r.Read, idBuf)
			_ = r.Close()
		}
	}
	after.read()
	if err != nil {
		t.Fatalf("%s: %v", comp, err)
	}
	return after.total - before.total, records
}

// scDrain calls read until io.EOF and returns the records it returned.
func scDrain[T any](read func([]T) (int, error), buf []T) (int, error) {
	total := 0
	for {
		n, err := read(buf)
		total += n
		if errors.Is(err, io.EOF) {
			return total, nil
		}
		if err != nil {
			return total, err
		}
	}
}

// scDrainSlack bounds the pool refills of io.Discard's drain buffer: six
// regions, 8192+24 bytes each.
const scDrainSlack = 6 * (8192 + 24)

// TestStreamComponents_MemoryIndependentOfSize streams each component at 1x
// and 16x and requires the reader to allocate the same bytes for both, so its
// memory is bounded by its buffers and the caller's batch, not by the
// component.
//
// The slack, scDrainSlack, is the one allocation that is not deterministic:
// draining a region through the checksum ends in io.Copy(io.Discard, ...),
// whose 8 KiB buffer (plus its 24-byte slice header) comes from a sync.Pool
// that the race detector, or a GC, empties at random (io/io.go blackHolePool,
// sync/pool.go Put). A CSR stream drains at most six regions. A structure
// sized by the component would differ by a multiple of the 15x extra records,
// hundreds of KiB here.
func TestStreamComponents_MemoryIndependentOfSize(t *testing.T) {
	small, large := scOpen(t, scScaled(t, 1)), scOpen(t, scScaled(t, 16))
	for _, comp := range []string{CSRFile, MapperFile, LabelsFile, TombstonesFile} {
		t.Run(comp, func(t *testing.T) {
			// Warm once, so one-off lazily initialised state is not charged
			// to the first measured run; then keep the smallest of three runs
			// per size, because the sample is process-wide and a runtime or
			// test-framework allocation can only add to it.
			scStreamAlloc(t, small, comp)
			a1, a16 := ^uint64(0), ^uint64(0)
			var n1, n16 int
			for range 3 {
				a, n := scStreamAlloc(t, small, comp)
				a1, n1 = min(a1, a), n
				a, n = scStreamAlloc(t, large, comp)
				a16, n16 = min(a16, a), n
			}
			t.Logf("%s: 1x %d records %d B allocated; 16x %d records %d B allocated", comp, n1, a1, n16, a16)
			if n16 != 16*n1 || n1 == 0 {
				t.Fatalf("records %d and %d: the 16x component is not 16 times the 1x one", n1, n16)
			}
			if a16 > a1+scDrainSlack {
				t.Errorf("16x component allocated %d B, 1x %d B: reader memory grows with the component", a16, a1)
			}
		})
	}
}

// TestStreamComponents_ScaledFixtureValid guards the memory test against a
// vacuous fixture: the scaled components are accepted by the whole readers.
func TestStreamComponents_ScaledFixtureValid(t *testing.T) {
	m := scScaled(t, 1)
	man := scManifest(t, m)
	for _, e := range man.Files {
		if got := crc32.Checksum(m.get(filepath.Join(scDir, e.Name)), castagnoli); got != e.CRC32C {
			t.Fatalf("%s crc mismatch", e.Name)
		}
		if d, err := scCompare(t, m, e.Name, 256); d != "" || err != nil {
			t.Errorf("%s: %s %v", e.Name, d, err)
		}
	}
}
