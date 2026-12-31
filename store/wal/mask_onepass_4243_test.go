package wal

// mask_onepass_4243_test.go — a record is masked while it is copied into the log, by words, and the bytes are those
// of the two passes before (rmp #4243). Layer: short.

import (
	"bytes"
	"crypto/subtle"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// twoPasses4243 masks b in place as the writer did before: with a pattern of a whole sector.
func twoPasses4243(b []byte, m uint16, off int) {
	if m == 0 {
		return
	}
	var pattern [sectorSize]byte
	for i := 0; i < len(pattern); i += 8 {
		binary.LittleEndian.PutUint64(pattern[i:], maskWord(m, off))
	}
	for len(b) > 0 {
		b = b[subtle.XORBytes(b, b, pattern[:]):]
	}
}

// TestMaskCopyIsTheOldMask_4243: every length up to some words over a sector, every alignment of source and
// target, both parities of the offset; in place and to another place. Nothing beside the target changes.
func TestMaskCopyIsTheOldMask_4243(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	src := make([]byte, sectorSize+100)
	for i := range src {
		src[i] = byte(r.Uint32())
	}
	check := func(n, at, to, off int, m uint16) {
		p := src[at : at+n]
		want := bytes.Clone(p)
		twoPasses4243(want, m, off)
		dst := bytes.Repeat([]byte{0xA5}, to+n+8)
		maskCopy(dst[to:], p, m, off)
		if !bytes.Equal(dst[to:to+n], want) {
			t.Fatalf("%d bytes from %d to %d, offset %d, pattern %#x: not the bytes of the two passes", n, at, to, off, m)
		}
		if bytes.Count(dst[:to], []byte{0xA5}) != to || bytes.Count(dst[to+n:], []byte{0xA5}) != 8 {
			t.Fatalf("%d bytes from %d to %d: a byte beside them changed", n, at, to)
		}
		in := bytes.Clone(p)
		maskPayload(in, m, off)
		if !bytes.Equal(in, want) {
			t.Fatalf("%d bytes in place, offset %d, pattern %#x: not the bytes of the two passes", n, off, m)
		}
		maskPayload(in, m, off)
		if !bytes.Equal(in, p) {
			t.Fatalf("%d bytes, offset %d, pattern %#x: a second mask does not take the first away", n, off, m)
		}
	}
	for n := range sectorSize + 80 {
		check(n, n%9, n%7, n&1, uint16(r.Uint32()))
	}
	for range testfw.AtLeast(r, 2000) {
		m := uint16(r.Uint32())
		if r.IntN(8) == 0 {
			m = 0
		}
		check(r.IntN(100), r.IntN(16), r.IntN(16), r.IntN(5), m)
	}
}

// TestLogBytesOfAFixedRun_4243: the file of a log, whose buffer is filled several times so that frames wrap around its end
// at every kind of place, holds frame for frame the header and the payload as two passes make them.
func TestLogBytesOfAFixedRun_4243(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	path := filepath.Join(env.TempDir(), "wal")
	w, err := OpenWithOptions(path, Options{FrameVersion: PagedVersion, BufferBytes: MinBufferBytes})
	if err != nil {
		t.Fatal(err)
	}
	var records [][]byte
	for total := int64(0); total < 3*MinBufferBytes; {
		n := 1 + r.IntN(400)
		if r.IntN(4) == 0 {
			n = 1 + r.IntN(60_000)
		}
		data := make([]byte, n) // zeros at the end of a record are what makes a mask needed
		for i := range r.IntN(n + 1) {
			data[i] = byte(r.Uint32())
		}
		rec, err := EncodeRecord(nil, &Record{Type: RecSys, Main: AppendSysMain(nil, SysTokenCreate, data)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.AppendRecord(rec); err != nil {
			t.Fatal(err)
		}
		records = append(records, rec)
		total += int64(len(rec) + PagedHeaderSize)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(SegmentPath(path, 1)) //nolint:gosec // G304: the test's own log
	if err != nil {
		t.Fatal(err)
	}
	b = b[segHeaderSize:]
	masked := 0
	for i, rec := range records {
		h, err := parsePagedHeader(b)
		if err != nil {
			t.Fatalf("record %d: %v", i, err)
		}
		m, ok := maskOf(rec)
		if !ok || h.mask != m || h.payloadCRC != crc32Castagnoli(rec) || int(h.length) != len(rec) {
			t.Fatalf("record %d of %d bytes: header %+v, want pattern %#x", i, len(rec), h, m)
		}
		if m != 0 {
			masked++
		}
		want := bytes.Clone(rec)
		twoPasses4243(want, m, 0)
		if got := b[PagedHeaderSize : PagedHeaderSize+len(rec)]; !bytes.Equal(got, want) {
			t.Fatalf("record %d of %d bytes: not the bytes of the two passes", i, len(rec))
		}
		b = b[PagedHeaderSize+len(rec):]
	}
	if len(b) != 0 || masked == 0 {
		t.Fatalf("%d bytes after the last record; %d of %d records masked", len(b), masked, len(records))
	}
}
