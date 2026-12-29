package migrate

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/migrate/legacylog"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// TestSortLargeRecords_4062 sorts records of all sizes, below and above what the buffer
// takes: from memory, from runs and over several merge passes. A record above a quarter of
// the buffer was refused, so a store with a value of 17 MB did not migrate in 512 MiB.
func TestSortLargeRecords_4062(t *testing.T) {
	env := testfw.Begin(t)
	const chunk = minFanIn * readerBufBytes
	for _, records := range []int{2, 40, 600} {
		dir := t.TempDir()
		s, err := newSorter(dir, "test", chunk, compareRecords)
		if err != nil {
			t.Fatal(err)
		}
		want := make([][]byte, 0, records)
		large := 0
		for i := range records {
			n := env.Rand().IntN(200)
			if i%2 == 1 {
				n = chunk/4 + env.Rand().IntN(chunk/8)
				large++
			}
			// Equal first bytes, then the sequence number, as in the records of a node.
			rec := appendU64(appendU64(nil, uint64(env.Rand().IntN(3))), uint64(i))
			rec = append(rec, bytes.Repeat([]byte{byte(i)}, n)...)
			want = append(want, rec)
			if err := s.add(rec); err != nil {
				t.Fatalf("add a record of %d bytes: %v", len(rec), err)
			}
			if held := cap(s.buf) + recRefBytes*cap(s.recs); held > chunk {
				t.Fatalf("%d bytes held, the buffer is %d", held, chunk)
			}
		}
		slices.SortFunc(want, bytes.Compare)
		c, err := s.finish(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for ; c.valid; c.advance() {
			if n >= len(want) || !bytes.Equal(c.rec, want[n]) {
				t.Fatalf("%d records, %d large: record %d differs", records, large, n)
			}
			n++
		}
		if c.err != nil || n != len(want) {
			t.Errorf("%d of %d records, %v", n, len(want), c.err)
		}
		if err := c.close(); err != nil {
			t.Error(err)
		}
		left, err := os.ReadDir(dir)
		if err != nil || len(left) != 0 {
			t.Errorf("%d files left, %v", len(left), err)
		}
	}
}

// TestCheckIndexCount_4062: the gate counts what takes a tree in the new store.
func TestCheckIndexCount_4062(t *testing.T) {
	testfw.Begin(t)
	rep := func(indexes, uniques int) *TailReport {
		r := &TailReport{
			Indexes:     []legacylog.IndexRecord{{Name: "types", Kind: txn.IndexKindRelLookup}},
			Constraints: []legacylog.ConstraintRecord{{Name: "n", Kind: txn.ConstraintNotNull}},
		}
		for i := range indexes {
			r.Indexes = append(r.Indexes, legacylog.IndexRecord{Name: fmt.Sprint("i", i), Kind: txn.IndexKindHash})
		}
		for i := range uniques {
			r.Constraints = append(r.Constraints, legacylog.ConstraintRecord{Name: fmt.Sprint("u", i), Kind: txn.ConstraintUnique})
		}
		return r
	}
	if err := checkIndexCount(rep(4000, 80)); err != nil {
		t.Errorf("4,080: %v", err)
	}
	err := checkIndexCount(rep(4000, 83))
	if !errors.Is(err, ErrTooManyIndexes) || !strings.Contains(err.Error(), "4083 indexes") || !strings.Contains(err.Error(), "drop at least 3 of") {
		t.Errorf("4,083: %v, want ErrTooManyIndexes with the numbers", err)
	}
}
