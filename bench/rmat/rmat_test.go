package rmat

import (
	"errors"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
)

func TestGenerate_CountsMatchSpec(t *testing.T) {
	t.Parallel()
	loader := bulk.New(bulk.Options{})
	spec := Spec{Scale: 6, EdgeFactor: 4, Seed: 17}
	n, m, err := Generate(spec, loader)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if n != 64 || m != 256 {
		t.Fatalf("n=%d m=%d, want 64/256", n, m)
	}
	if loader.Rows() != int(m) {
		t.Fatalf("loader.Rows = %d, want %d", loader.Rows(), m)
	}
}

func TestGenerate_Deterministic(t *testing.T) {
	t.Parallel()
	la := bulk.New(bulk.Options{})
	lb := bulk.New(bulk.Options{})
	spec := Spec{Scale: 4, EdgeFactor: 8, Seed: 7}
	if _, _, err := Generate(spec, la); err != nil {
		t.Fatalf("Generate la: %v", err)
	}
	if _, _, err := Generate(spec, lb); err != nil {
		t.Fatalf("Generate lb: %v", err)
	}
	if la.Rows() != lb.Rows() {
		t.Fatalf("same seed gave different row counts: %d vs %d", la.Rows(), lb.Rows())
	}
}

func TestGenerate_Defaults(t *testing.T) {
	t.Parallel()
	loader := bulk.New(bulk.Options{})
	n, m, err := Generate(DefaultSpec(), loader)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if n != 1024 || m != 16384 {
		t.Fatalf("defaults: n=%d m=%d, want 1024/16384", n, m)
	}
}

// TestGenerate_LoaderRefusalReturned is the regression test for #3706:
// a loader whose row cap is below EdgeFactor * 2^Scale refuses an edge,
// and Generate must return that refusal instead of reporting every edge
// as produced.
func TestGenerate_LoaderRefusalReturned(t *testing.T) {
	env := testfw.Begin(t)
	spec := Spec{Scale: 4, EdgeFactor: 2, Seed: 3} // m = 32 edges
	const m = 32
	maxRows := 1 + env.Rand().IntN(m-1) // [1, m-1]: 0 means no cap
	loader := bulk.New(bulk.Options{MaxRows: maxRows})
	n, edges, err := Generate(spec, loader)
	if !errors.Is(err, bulk.ErrTooManyRows) {
		t.Fatalf("MaxRows=%d: err = %v, want bulk.ErrTooManyRows", maxRows, err)
	}
	if n != 16 {
		t.Fatalf("n = %d, want 16", n)
	}
	if edges != uint64(maxRows) || loader.Rows() != maxRows {
		t.Fatalf("MaxRows=%d: edges = %d, loader.Rows = %d, want both %d", maxRows, edges, loader.Rows(), maxRows)
	}
}
