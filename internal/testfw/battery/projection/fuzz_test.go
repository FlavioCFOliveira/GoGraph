package projection_test

import (
	"errors"
	"math/rand/v2"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store/csrfile"
)

// fuzzFixtureSeed seeds the fuzz target's fixture: a constant, because fuzz
// workers redraw the master seed and the fixture must be the same in every
// worker for a crasher to reproduce.
const fuzzFixtureSeed = 0x3664

// csrfileErrors are the typed refusals of a csrfile header or body.
var csrfileErrors = []error{
	csrfile.ErrBadMagic, csrfile.ErrUnsupportedVersion, csrfile.ErrUnsupportedByteOrder,
	csrfile.ErrUnknownWeightKind, csrfile.ErrFileCorrupted, csrfile.ErrHeaderTooShort,
	csrfile.ErrHeaderInconsistent,
}

func typedCSRError(err error) bool {
	for _, e := range csrfileErrors {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// FuzzCSRFileHeader: arbitrary bytes, seeded with valid files of every shape
// and their headers, never make DecodeHeader or OpenWith panic; every
// refusal is one of csrfile's typed errors, and a file that opens has a
// header DecodeHeader accepts and the offsets its header announces.
func FuzzCSRFileHeader(f *testing.F) {
	testfw.Begin(f)
	r := rand.New(rand.NewPCG(fuzzFixtureSeed, fuzzFixtureSeed)) //nolint:gosec // G404: deterministic test fixture data, not a secret
	d := simdisk.NewDisk(fuzzFixtureSeed, 0)
	dir := "/fuzz/csr"
	mkSimDir(f, d, dir)
	fsys := d.CSRFS()
	seedPath := filepath.Join(dir, "seed.csr")
	for _, c := range []struct{ n, e int }{{1, 1}, {3, 7}, {40, 200}} {
		if _, err := csrfile.WriteToFileWith(fsys, seedPath, randomCSR(r, c.n, c.e, func(r *rand.Rand) float64 { return r.Float64() })); err != nil {
			f.Fatal(err)
		}
		data, err := fsys.ReadFile(seedPath)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(data)
		f.Add(data[:csrfile.HeaderSize])
	}
	f.Add([]byte{})
	f.Add([]byte("GGCS"))
	path := filepath.Join(dir, "input.csr")
	f.Fuzz(func(t *testing.T, data []byte) {
		h, herr := csrfile.DecodeHeader(data)
		if herr != nil && !typedCSRError(herr) {
			t.Fatalf("DecodeHeader: untyped error %v", herr)
		}
		w, err := fsys.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(w.Sync(), w.Close()); err != nil {
			t.Fatal(err)
		}
		rd, err := csrfile.OpenWith(fsys, path)
		if err != nil {
			if !typedCSRError(err) {
				t.Fatalf("OpenWith of %d bytes: untyped error %v", len(data), err)
			}
			return
		}
		defer func() {
			if err := rd.Close(); err != nil {
				t.Errorf("close: %v", err)
			}
		}()
		if herr != nil {
			t.Fatalf("OpenWith accepted a file whose header DecodeHeader refuses: %v", herr)
		}
		if rd.Header() != h {
			t.Fatalf("OpenWith header %+v, DecodeHeader %+v", rd.Header(), h)
		}
		if got := uint64(len(rd.Vertices())); got != h.NVertices {
			t.Fatalf("%d offsets, header announces %d", got, h.NVertices)
		}
		if got := uint64(len(rd.Edges())); got != h.NEdges {
			t.Fatalf("%d edges, header announces %d", got, h.NEdges)
		}
	})
}
