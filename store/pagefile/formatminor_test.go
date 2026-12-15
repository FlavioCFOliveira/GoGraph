package pagefile

// formatminor_test.go — the format 1.1 gate (task 3524, decision D629): new
// stores are created with FormatMinor 1, Open accepts minors 0 and 1 when
// every file agrees, and a minor above FormatMinor is a format error.

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFileHeaderFormatMinor(t *testing.T) {
	for _, minor := range []uint16{FormatMinorWholeChains, FormatMinorPackedChains} {
		var p [PageSize]byte
		h := FileHeader{Kind: FileKindProps, StoreID: 5, Weight: WeightEncoding{Kind: WeightNone}, FormatMinor: minor}
		if err := EncodeFileHeader(h, &p); err != nil {
			t.Fatalf("minor %d: %v", minor, err)
		}
		got, err := DecodeFileHeader(&p, FileKindProps)
		if err != nil || got != h {
			t.Fatalf("minor %d: DecodeFileHeader = %+v, %v; want %+v", minor, got, err, h)
		}
		if got.PacksChains() != (minor == FormatMinorPackedChains) {
			t.Fatalf("minor %d: PacksChains = %v", minor, got.PacksChains())
		}
	}
	var p [PageSize]byte
	h := FileHeader{Kind: FileKindProps, StoreID: 5, FormatMinor: FormatMinor + 1}
	if err := EncodeFileHeader(h, &p); !errors.Is(err, ErrFormat) {
		t.Fatalf("EncodeFileHeader of minor %d = %v, want ErrFormat", FormatMinor+1, err)
	}
	if !IsZeroPage(&p) {
		t.Fatal("a refused header was written")
	}
}

// writeHeader rewrites page 0 of file k in dir with minor.
func writeHeader(t *testing.T, dir string, k FileKind, minor uint16) {
	t.Helper()
	path := filepath.Join(dir, PagesDir, k.String())
	f, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // G304: a data file of the test's own t.TempDir store
	if err != nil {
		t.Fatal(err)
	}
	var page [PageSize]byte
	if _, err := f.ReadAt(page[:], 0); err != nil {
		t.Fatal(err)
	}
	h, err := DecodeFileHeader(&page, k)
	if err != nil {
		t.Fatal(err)
	}
	h.FormatMinor = minor
	if err := EncodeFileHeader(h, &page); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(page[:], 0); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestOpenAllFormatMinor(t *testing.T) {
	const id = 42
	weight := WeightEncoding{Kind: WeightNone}
	newStore := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		if err := Create(dir, CreateOptions{StoreID: id, Weight: weight}); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	open := func(dir string) (*DataFiles, error) {
		return OpenAll(dir, OpenOptions{IOMode: DefaultIOMode, StoreID: id, Weight: &weight})
	}
	t.Run("created as 1.1", func(t *testing.T) {
		d, err := open(newStore(t))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = d.Close() }() // read-only use
		if d.FormatMinor() != FormatMinor || !d.PacksChains() {
			t.Fatalf("new store: minor %d packs %v, want %d true", d.FormatMinor(), d.PacksChains(), FormatMinor)
		}
	})
	t.Run("1.0 opens", func(t *testing.T) {
		dir := newStore(t)
		for _, k := range FileKinds() {
			writeHeader(t, dir, k, FormatMinorWholeChains)
		}
		d, err := open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = d.Close() }() // read-only use
		if d.FormatMinor() != FormatMinorWholeChains || d.PacksChains() {
			t.Fatalf("1.0 store: minor %d packs %v", d.FormatMinor(), d.PacksChains())
		}
	})
	t.Run("files disagree", func(t *testing.T) {
		dir := newStore(t)
		writeHeader(t, dir, FileKindProps, FormatMinorWholeChains)
		d, err := open(dir)
		if !errors.Is(err, ErrFormat) {
			if d != nil {
				_ = d.Close() // unexpected success
			}
			t.Fatalf("OpenAll with mixed minors = %v, want ErrFormat", err)
		}
	})
}
