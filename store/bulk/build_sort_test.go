package bulk

// Tests of the external sorter of the paged bulk builder (sprint 382 task
// 3501): unsorted input comes out sorted and complete, in memory, with one
// merge, and with intermediate merge passes; the budget is held and returned;
// run files are removed; oversized records and cancellation are refused.
//
// Layer: short.

import (
	"bytes"
	"context"
	"errors"
	"math/rand/v2"
	"os"
	"slices"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// osScratch returns a scratch space in dir on the operating system.
func osScratch(dir string) *scratchSpace { return newScratch(pagefile.NewOSFS(nil), dir) }

// sortAccount returns an account with room for budget bytes.
func sortAccount(t *testing.T, budget int64) *memtrack.Account {
	t.Helper()
	b, err := memtrack.NewBudget(budget+1, 1) // a shared pool of exactly budget bytes
	if err != nil {
		t.Fatal(err)
	}
	a, err := b.Account("sort-test")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// randomRecords returns n records of 1 to maxLen random bytes, with
// duplicates.
func randomRecords(rng *rand.Rand, n, maxLen int) [][]byte {
	recs := make([][]byte, n)
	for i := range recs {
		if i > 0 && rng.IntN(10) == 0 {
			recs[i] = slices.Clone(recs[rng.IntN(i)]) // a duplicate
			continue
		}
		r := make([]byte, 1+rng.IntN(maxLen))
		for j := range r {
			r[j] = byte(rng.IntN(4)) // a small alphabet: long common prefixes
		}
		recs[i] = r
	}
	return recs
}

func TestSorterSortsUnsortedInput(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		chunk      int
		n, maxLen  int
		wantRuns   bool
		wantPasses bool
	}{
		{"in-memory", 1 << 20, 2000, 40, false, false},
		{"one-merge", 4 * readerBufBytes, 30000, 40, true, false},
		{"multi-pass", minFanIn * readerBufBytes, 60000, 60, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewPCG(3501, uint64(tc.n))) //nolint:gosec // G404: deterministic test data
			recs := randomRecords(rng, tc.n, tc.maxLen)
			scratch := t.TempDir()
			acct := sortAccount(t, int64(tc.chunk))
			s, err := newSorter(acct, osScratch(scratch), "test", tc.chunk, bytes.Compare)
			if err != nil {
				t.Fatal(err)
			}
			if acct.Used() != int64(tc.chunk) {
				t.Fatalf("sorter holds %d bytes of its account, want the chunk %d", acct.Used(), tc.chunk)
			}
			for _, r := range recs {
				if err := s.add(r); err != nil {
					t.Fatalf("add: %v", err)
				}
			}
			runs := len(s.runs)
			if (runs > 0) != tc.wantRuns {
				t.Fatalf("%d runs spilled, want spilling %v", runs, tc.wantRuns)
			}
			fanIn := max(minFanIn, tc.chunk/readerBufBytes)
			if (runs >= fanIn) != tc.wantPasses { // the last buffer spills at finish
				t.Fatalf("%d runs for a fan-in of %d, want intermediate passes %v", runs+1, fanIn, tc.wantPasses)
			}
			cur, err := s.finish(t.Context())
			if err != nil {
				t.Fatalf("finish: %v", err)
			}
			if tc.wantPasses && len(s.runs) > fanIn {
				t.Fatalf("%d runs left after the intermediate passes, fan-in %d", len(s.runs), fanIn)
			}
			var got [][]byte
			for cur.valid {
				got = append(got, slices.Clone(cur.rec))
				cur.advance()
			}
			if cur.err != nil {
				t.Fatalf("cursor: %v", cur.err)
			}
			want := slices.Clone(recs)
			slices.SortFunc(want, bytes.Compare)
			if len(got) != len(want) {
				t.Fatalf("sorted %d records, want %d", len(got), len(want))
			}
			for i := range want {
				if !bytes.Equal(got[i], want[i]) {
					t.Fatalf("record %d = %x, want %x", i, got[i], want[i])
				}
			}
			if err := cur.close(); err != nil {
				t.Fatalf("close: %v", err)
			}
			if acct.Used() != 0 {
				t.Fatalf("account holds %d bytes after close", acct.Used())
			}
			if left, err := os.ReadDir(scratch); err != nil || len(left) != 0 {
				t.Fatalf("scratch holds %v after close (%v)", left, err)
			}
		})
	}
}

func TestSorterRefusals(t *testing.T) {
	t.Parallel()
	const chunk = minFanIn * readerBufBytes
	t.Run("chunk-below-minimum", func(t *testing.T) {
		t.Parallel()
		_, err := newSorter(sortAccount(t, chunk), osScratch(t.TempDir()), "test", chunk-1, bytes.Compare)
		if !errors.Is(err, ErrBuildBudget) {
			t.Fatalf("newSorter = %v, want ErrBuildBudget", err)
		}
	})
	t.Run("account-exhausted", func(t *testing.T) {
		t.Parallel()
		_, err := newSorter(sortAccount(t, chunk-1), osScratch(t.TempDir()), "test", chunk, bytes.Compare)
		if !errors.Is(err, ErrBuildBudget) || !errors.Is(err, memtrack.ErrPoolExhausted) {
			t.Fatalf("newSorter = %v, want ErrBuildBudget wrapping ErrPoolExhausted", err)
		}
	})
	t.Run("record-above-quarter-chunk", func(t *testing.T) {
		t.Parallel()
		s, err := newSorter(sortAccount(t, chunk), osScratch(t.TempDir()), "test", chunk, bytes.Compare)
		if err != nil {
			t.Fatal(err)
		}
		defer s.release()
		if err := s.add(make([]byte, chunk/4)); err != nil {
			t.Fatalf("a record of chunk/4 bytes: %v", err)
		}
		if err := s.add(make([]byte, chunk/4+1)); !errors.Is(err, ErrBuildBudget) {
			t.Fatalf("a record above chunk/4 = %v, want ErrBuildBudget", err)
		}
	})
	t.Run("cancelled-merge-pass", func(t *testing.T) {
		t.Parallel()
		scratch := t.TempDir()
		acct := sortAccount(t, chunk)
		s, err := newSorter(acct, osScratch(scratch), "test", chunk, bytes.Compare)
		if err != nil {
			t.Fatal(err)
		}
		rng := rand.New(rand.NewPCG(1, 2)) //nolint:gosec // G404: deterministic test data
		for _, r := range randomRecords(rng, 40000, 40) {
			if err := s.add(r); err != nil {
				t.Fatal(err)
			}
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := s.finish(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("finish = %v, want context.Canceled", err)
		}
		s.release()
		if acct.Used() != 0 {
			t.Fatalf("account holds %d bytes after release", acct.Used())
		}
		if left, err := os.ReadDir(scratch); err != nil || len(left) != 0 {
			t.Fatalf("scratch holds %d files after release (%v)", len(left), err)
		}
	})
}
