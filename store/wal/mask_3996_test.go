package wal

import (
	"bytes"
	"errors"
	"math/bits"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// sectorsNotZero checks that every sector of the file holds two set bits of the frame b,
// for a frame at every offset inside a sector: one flipped bit leaves no sector of zeros.
func sectorsNotZero(t *testing.T, what string, b []byte) {
	t.Helper()
	for at := range sectorSize {
		for from := 0; from < len(b); {
			to := min(len(b), from+sectorSize-(at+from)%sectorSize)
			set := 0
			for i := from; i < to && set < 2; i++ {
				set += bits.OnesCount8(b[i])
			}
			if set < 2 {
				t.Fatalf("%s: at offset %d of a sector, bytes %d to %d of %d have %d set bits", what, at, from, to, len(b), set)
			}
			from = to
		}
	}
}

// framed returns payload as the writer puts it into a file.
func framed(t *testing.T, payload []byte) []byte {
	t.Helper()
	m, ok := maskOf(payload)
	if !ok {
		t.Fatalf("no pattern for %d bytes", len(payload))
	}
	b := make([]byte, PagedHeaderSize, PagedHeaderSize+len(payload))
	putPagedHeader(b, &frameHeader{length: uint32(len(payload)), payloadCRC: crc32Castagnoli(payload), mask: m})
	b = append(b, payload...)
	maskPayload(b[PagedHeaderSize:], m, 0)
	return b
}

// TestNoSectorOfAFrameIsZero: every kind of record, and payloads made of runs of one byte
// or two, some with a single bit changed, at every size around a sector and at every place in the file.
func TestNoSectorOfAFrameIsZero(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	check := func(what string, p []byte) {
		b := framed(t, p)
		sectorsNotZero(t, what, b)
		f, err := DecodePaged(bytes.NewReader(b))
		if err != nil || !bytes.Equal(f.Payload, p) {
			t.Fatalf("%s: read back: %v", what, err)
		}
	}
	for name, p := range v5SampleRecords(t) {
		check(name, p)
	}
	for n := range 4 { // the record that lost commits: no count delta, and zeros at its end
		main, err := AppendCommitMain(nil, CommitMain{CommitTS: uint64(n), Deltas: make([]CountDelta, n)})
		if err != nil {
			t.Fatal(err)
		}
		p, err := EncodeRecord(nil, &Record{Type: RecCommit, TxID: 1, Main: main})
		if err != nil {
			t.Fatal(err)
		}
		check("COMMIT", p)
	}
	for range testfw.AtLeast(r, 300) {
		p := make([]byte, 0, 4096)
		for len(p) < 1+r.IntN(4000) {
			pair := [2]byte{byte(r.IntN(3)), byte(r.IntN(3))}
			if r.IntN(3) == 0 {
				pair = [2]byte{byte(r.Uint32()), byte(r.Uint32())}
			}
			if r.IntN(2) == 0 {
				pair[1] = pair[0]
			}
			for i := range 1 + r.IntN(1400) {
				p = append(p, pair[i%2])
			}
		}
		if r.IntN(2) == 0 {
			p[r.IntN(len(p))] ^= 1 << r.IntN(8)
		}
		check("runs", p)
	}
	// Runs of each of the first patterns, so that they are all ruled out.
	p := make([]byte, 0, 300*(sectorSize+2)+1)
	for i := range uint32(300) {
		m := uint16(i * 0x9E37)
		p = append(p, bytes.Repeat([]byte{byte(m), byte(m >> 8)}, sectorSize/2+1)...)
	}
	check("the first patterns", append(p, 1))
}

// TestFlippedBitOfACommitIsDamage: a store was killed after an acknowledged commit whose
// COMMIT record, the last frame of its log, ends in zeros. One bit of the frame is
// flipped. The log is refused, wherever the frame lies; it once counted as an interrupted
// write when it ended just behind a sector boundary, and the commit was gone.
func TestFlippedBitOfACommitIsDamage(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	main, err := AppendCommitMain(nil, CommitMain{CommitTS: 9, TxHdrPtr: 77})
	if err != nil {
		t.Fatal(err)
	}
	commit, err := EncodeRecord(nil, &Record{Type: RecCommit, TxID: 1, Main: main})
	if err != nil {
		t.Fatal(err)
	}
	for tail := 1; tail <= 9; tail++ { // bytes of the frame behind the boundary
		path := filepath.Join(env.TempDir(), string(rune('a'+tail)), "wal")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		w, err := OpenWithOptions(path, Options{FrameVersion: PagedVersion})
		if err != nil {
			t.Fatal(err)
		}
		// Filler so that the last frame ends tail bytes behind a sector boundary.
		rec, err := EncodeRecord(nil, &Record{Type: RecSys, Main: AppendSysMain(nil, SysTokenCreate, []byte{1})})
		if err != nil {
			t.Fatal(err)
		}
		end := segHeaderSize + 2*PagedHeaderSize + len(rec) + len(commit)
		pad := make([]byte, ((tail-end)%sectorSize+sectorSize)%sectorSize)
		for i := range pad {
			pad[i] = byte(1 + r.IntN(255))
		}
		if rec, err = EncodeRecord(nil, &Record{Type: RecSys, Main: AppendSysMain(nil, SysTokenCreate, append([]byte{1}, pad...))}); err != nil {
			t.Fatal(err)
		}
		for _, p := range [][]byte{rec, commit} {
			if _, err := w.AppendRecord(p); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		seg := SegmentPath(path, 1)
		b, err := os.ReadFile(seg) //nolint:gosec // G304: the test's own log
		if err != nil {
			t.Fatal(err)
		}
		if len(b)%sectorSize != tail {
			t.Fatalf("the log ends %d bytes behind a boundary, want %d", len(b)%sectorSize, tail)
		}
		frame := PagedHeaderSize + len(commit)
		b[len(b)-frame+r.IntN(frame-tail)] ^= 1 << r.IntN(8) // in front of the boundary
		if err := os.WriteFile(seg, b, 0o600); err != nil {  //nolint:gosec // G703: the test's own log
			t.Fatal(err)
		}
		w, err = OpenWithOptions(path, Options{FrameVersion: PagedVersion, RefuseUncleanTail: true})
		if err == nil {
			_ = w.Close()
		}
		if !errors.As(err, new(*LogDamageError)) {
			t.Errorf("%d bytes behind the boundary: open = %v, and the acknowledged commit is gone; want damage", tail, err)
		}
	}
}

func BenchmarkMaskOf(b *testing.B) {
	page := make([]byte, 16<<10)
	r := rand.New(rand.NewPCG(3996, 0)) //nolint:gosec // G404: test data, the same in every run
	for i := range page[:4000] {
		page[i] = byte(r.IntN(256))
	}
	page[len(page)-1] = 1
	b.SetBytes(int64(len(page)))
	for b.Loop() {
		m, _ := maskOf(page)
		maskPayload(page, m, 0)
		maskPayload(page, m, 0)
	}
}
