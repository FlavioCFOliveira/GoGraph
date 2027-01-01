package pagefile

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func header2(t *testing.T) *[PageSize]byte {
	t.Helper()
	var p [PageSize]byte
	h := FileHeader{Kind: FileKindDense, StoreID: 7, Weight: WeightEncoding{Kind: WeightCodec}, Codecs: CodecNames{Key: "key/é", Weight: "w"}}
	if err := EncodeFileHeader(h, &p); err != nil {
		t.Fatal(err)
	}
	if got, err := DecodeFileHeader(&p, FileKindDense); err != nil || got != h {
		t.Fatalf("round trip: %+v, %v", got, err)
	}
	return &p
}

// TestReservedBytesOfPage0: every reserved byte is refused with a format error, also
// when the checksum is right. The checksum of the header does not cover the stamps.
func TestReservedBytesOfPage0(t *testing.T) {
	testfw.Begin(t)
	good := header2(t)
	reserved := func(i int) bool {
		return i >= 45 && i < 48 || i >= 99 && i < 128 || i >= 256 && i < 4096 || i >= 12288
	}
	for i := range PageSize {
		if !reserved(i) {
			continue
		}
		p := *good
		p[i] = 1
		SetCRC(&p, 0, FileKindDense, 0)
		if _, err := DecodeFileHeader(&p, FileKindDense); !errors.Is(err, ErrFormat) || errors.Is(err, ErrCorrupt) {
			t.Fatalf("reserved byte %d: %v, want a format error", i, err)
		}
	}
	p := *good
	for i := 4096; i < 12288; i++ {
		p[i] = 0xAA
	}
	if _, err := DecodeFileHeader(&p, FileKindDense); err != nil {
		t.Errorf("the header depends on the stamps: %v", err)
	}
}

func TestCodecNamesValidate(t *testing.T) {
	testfw.Begin(t)
	for _, tc := range []struct {
		name string
		ok   bool
	}{{"", true}, {strings.Repeat("a", 64), true}, {strings.Repeat("a", 65), false}, {"a\x00b", false}, {"\xff", false}, {"é", true}} {
		if err := (CodecNames{Key: tc.name}).Validate(); (err == nil) != tc.ok || err != nil && !errors.Is(err, ErrFormat) {
			t.Errorf("%q: %v, want ok %v", tc.name, err, tc.ok)
		}
	}
}

func TestStamps(t *testing.T) {
	testfw.Begin(t)
	page := header2(t)
	put := func(p *[PageSize]byte, s Stamp) {
		EncodeStamp(s, (*[StampBlockBytes]byte)(p[StampOffset(s.Seq):]))
	}
	if _, ok, err := DecodeStamps(page, FileKindDense, 7); err != nil || ok != [2]bool{} {
		t.Fatalf("empty slots: %v, %v", ok, err)
	}
	odd := Stamp{Kind: FileKindDense, StoreID: 7, Lineage: 8, Seq: 3, RedoPos: 4, FilePages: 5}
	even := odd
	even.Seq = 4
	put(page, odd)
	put(page, even)
	got, ok, err := DecodeStamps(page, FileKindDense, 7)
	if err != nil || ok != [2]bool{true, true} || got != [2]Stamp{even, odd} {
		t.Fatalf("round trip: %+v, %v, %v", got, ok, err)
	}
	if StampOffset(3) != 8192 || StampOffset(4) != 4096 {
		t.Errorf("slots at %d and %d", StampOffset(3), StampOffset(4))
	}
	// Damage empties the slot; an intact stamp with an unknown byte is a format error.
	for i := range stampBytes {
		p := *page
		p[8192+i] ^= 1
		if _, ok, err := DecodeStamps(&p, FileKindDense, 7); err != nil || ok != [2]bool{true, false} {
			t.Fatalf("byte %d flipped: %v, %v", i, ok, err)
		}
	}
	for i := range StampBlockBytes {
		if i != 4 && i != 7 && (i < 48 || i >= 124 && i < 128) {
			continue
		}
		p := *page
		b := p[8192:]
		b[i]++
		binary.LittleEndian.PutUint32(b[124:], crc32.Checksum(b[:124], castagnoli))
		if _, _, err := DecodeStamps(&p, FileKindDense, 7); !errors.Is(err, ErrFormat) {
			t.Fatalf("byte %d of an intact stamp: %v, want a format error", i, err)
		}
	}
	for _, err := range []error{second(DecodeStamps(page, FileKindIndex, 7)), second(DecodeStamps(page, FileKindDense, 9))} {
		if !errors.Is(err, ErrFormat) {
			t.Errorf("stamp of another file or store: %v", err)
		}
	}
	p := *page
	copy(p[4096:8192], page[8192:12288])
	if err := second(DecodeStamps(&p, FileKindDense, 7)); !errors.Is(err, ErrFormat) {
		t.Errorf("stamp in the wrong slot: %v", err)
	}
}

func second(_ [2]Stamp, _ [2]bool, err error) error { return err } //nolint:gocritic // hugeParam: a test helper

// TestOpenAllRefusesOtherFormats: a file of a development build, one of another codec,
// and files that disagree.
func TestOpenAllRefusesOtherFormats(t *testing.T) {
	env := testfw.Begin(t)
	names := CodecNames{Key: "k", Weight: ""}
	open := func(t *testing.T, change func(dir string), opened *CodecNames) error {
		t.Helper()
		dir := filepath.Join(env.TempDir(), "db")
		if err := Create(dir, CreateOptions{StoreID: 42, Lineage: 43, Codecs: names}); err != nil {
			t.Fatal(err)
		}
		if change != nil {
			change(dir)
		}
		d, err := OpenAll(dir, OpenOptions{StoreID: 42, Codecs: opened})
		if err != nil {
			return err
		}
		if s, ok := d.Stamps(FileKindUndo); ok != [2]bool{false, true} || s[1] != (Stamp{Kind: FileKindUndo, StoreID: 42, Lineage: 43, Seq: 1, FilePages: 12}) {
			t.Errorf("stamps of a new store: %+v, %v", s, ok)
		}
		return d.Close()
	}
	edit := func(k FileKind, f func(p *[PageSize]byte)) func(string) {
		return func(dir string) {
			path := filepath.Join(dir, PagesDir, k.String())
			b, err := os.ReadFile(path) //nolint:gosec // G304: a file of the test
			if err != nil {
				t.Fatal(err)
			}
			f((*[PageSize]byte)(b))
			if err := os.WriteFile(path, b, 0o600); err != nil { //nolint:gosec // G703: a file of the test
				t.Fatal(err)
			}
		}
	}
	if err := open(t, nil, nil); err != nil {
		t.Errorf("unchecked names: %v", err)
	}
	if err := open(t, nil, &CodecNames{Key: "k"}); err != nil {
		t.Errorf("equal names: %v", err)
	}
	var mismatch *CodecMismatchError
	for _, n := range []CodecNames{{Key: "x"}, {}, {Key: "k", Weight: "w"}} {
		if err := open(t, nil, &n); !errors.As(err, &mismatch) || !errors.Is(err, ErrFormat) {
			t.Errorf("opened with %+v: %v", n, err)
		}
	}
	development := edit(FileKindNodes, func(p *[PageSize]byte) {
		clear(p[96:]) // page 0 of format 1.1: no name, no stamp, a checksum of the whole page
		binary.LittleEndian.PutUint16(p[36:], 1)
		crc := crc32.Update(crc32.Update(0, castagnoli, p[:8]), castagnoli, p[12:])
		binary.LittleEndian.PutUint32(p[8:], updateTail(crc, 0, FileKindNodes))
	})
	if err := open(t, development, nil); !errors.Is(err, ErrDevelopmentStore) || !errors.Is(err, ErrFormat) {
		t.Errorf("development store: %v", err)
	}
	other := edit(FileKindUndo, func(p *[PageSize]byte) {
		p[128] = 'x'
		SetCRC(p, 0, FileKindUndo, 0)
	})
	if err := open(t, other, nil); !errors.Is(err, ErrFormat) {
		t.Errorf("files that disagree: %v", err)
	}
}
