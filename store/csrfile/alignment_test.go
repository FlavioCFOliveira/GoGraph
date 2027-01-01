package csrfile_test

import (
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/store/csrfile"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
)

// TestCSRFile_SectionAlignment verifies that every typed section in
// the file starts at an offset that is a multiple of [csrfile.Alignment] (64),
// and that the tail CRC offset is at least 8-byte aligned. Both the
// in-memory Header values and the raw file bytes are checked.
func TestCSRFile_SectionAlignment(t *testing.T) {
	t.Parallel()

	// Build a small directed graph so the edge and vertex sections are
	// both non-empty and the writer must actually lay them out.
	c := csr.BuildFromAdjList(shapeAdj(t, shapegen.Grid(4, 4, true)))

	path := filepath.Join(t.TempDir(), "alignment.csr")
	if _, err := csrfile.WriteToFile[int64](path, c); err != nil {
		t.Fatalf("WriteToFile: %v", err)
	}

	r, err := csrfile.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = r.Close() }()

	h := r.Header()

	// The header constant stored in the file must match the build constant.
	if h.Alignment != csrfile.Alignment {
		t.Errorf("Header.Alignment = %d, want %d", h.Alignment, csrfile.Alignment)
	}

	// Every typed section must start on a csrfile.Alignment-byte boundary.
	if h.VerticesOffset%csrfile.Alignment != 0 {
		t.Errorf("VerticesOffset %d not %d-byte aligned", h.VerticesOffset, csrfile.Alignment)
	}
	if h.EdgesOffset%csrfile.Alignment != 0 {
		t.Errorf("EdgesOffset %d not %d-byte aligned", h.EdgesOffset, csrfile.Alignment)
	}
	// WeightsOffset is 0 for unweighted files; if present it must be aligned.
	if h.WeightsOffset != 0 && h.WeightsOffset%csrfile.Alignment != 0 {
		t.Errorf("WeightsOffset %d not %d-byte aligned", h.WeightsOffset, csrfile.Alignment)
	}
	// TailCRC is a uint32; the spec requires it to be at least 8-byte
	// aligned (AlignUp rounds the preceding section up to csrfile.Alignment which
	// is a multiple of 8).
	if h.TailCRCOffset%8 != 0 {
		t.Errorf("TailCRCOffset %d not 8-byte aligned", h.TailCRCOffset)
	}

	// Verify the same invariants hold in the raw byte layout of the
	// mmap'd file — this catches any divergence between the cached
	// header and the on-disk content.
	if len(csrfile.MappingForTest(r)) == 0 {
		t.Fatal("mmap region is empty")
	}
	rawH, decErr := csrfile.DecodeHeader(csrfile.MappingForTest(r)[:csrfile.HeaderSize])
	if decErr != nil {
		t.Fatalf("DecodeHeader from raw bytes: %v", decErr)
	}
	if rawH.VerticesOffset%csrfile.Alignment != 0 {
		t.Errorf("raw VerticesOffset %d not %d-byte aligned", rawH.VerticesOffset, csrfile.Alignment)
	}
	if rawH.EdgesOffset%csrfile.Alignment != 0 {
		t.Errorf("raw EdgesOffset %d not %d-byte aligned", rawH.EdgesOffset, csrfile.Alignment)
	}
	if rawH.WeightsOffset != 0 && rawH.WeightsOffset%csrfile.Alignment != 0 {
		t.Errorf("raw WeightsOffset %d not %d-byte aligned", rawH.WeightsOffset, csrfile.Alignment)
	}
	if rawH.TailCRCOffset%8 != 0 {
		t.Errorf("raw TailCRCOffset %d not 8-byte aligned", rawH.TailCRCOffset)
	}
}
