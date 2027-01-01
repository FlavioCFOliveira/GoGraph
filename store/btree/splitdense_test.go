package btree

import (
	"encoding/binary"
	"testing"
	"time"
)

// Interleaved-run shape of task 3528: creators take node ids from per-stream
// extents of 127 ids (pagefile.IDKind.ExtentIDs), or synthetic keys from
// per-writer blocks, and insert them one at a time in turn, so every stream
// inserts an ascending run into the middle of the key space.
const (
	runStreams = 8
	runExtent  = 127
)

// interleavedRunKeys returns rounds*runStreams*extent ids from 1, in
// insertion order: in round r, stream s owns extent r*runStreams+s, and the
// streams insert one id each in turn. Every round completes its extents, so
// the final key set is dense.
func interleavedRunKeys(rounds, extent int) []uint64 {
	keys := make([]uint64, 0, rounds*runStreams*extent)
	for r := range rounds {
		for j := range extent {
			for s := range runStreams {
				keys = append(keys, uint64((r*runStreams+s)*extent+j)+1)
			}
		}
	}
	return keys
}

// insertRuns inserts interleaved runs into tr, enough rounds for at least
// eight leaves at bulkLeafFill of entrySz-byte entries, and returns the mean
// fill of every leaf but the rightmost, in % of the body.
func insertRuns(t *testing.T, h *harness, tr *Tree, extent int, key func(uint64) []byte, value []byte, entrySz int) float64 {
	t.Helper()
	ctx := testCtx(t, 30*time.Second)
	lg := h.leafLogger()
	perRound := runStreams * extent
	rounds := (8*bulkLeafFill/entrySz + perRound - 1) / perRound
	for i, k := range interleavedRunKeys(rounds, extent) {
		if err := tr.Insert(ctx, Entry{Key: key(k), Value: value}, lg); err != nil {
			t.Fatalf("insert %d (key %d): %v", i, k, err)
		}
	}
	fills := leafFills(ctx, t, h, tr)
	if len(fills) < 4 {
		t.Fatalf("%d leaves, want at least 4", len(fills))
	}
	total := 0
	for _, u := range fills[:len(fills)-1] {
		total += u
	}
	mean := 100 * float64(total) / float64((len(fills)-1)*bodyBytes)
	t.Logf("%d leaves, mean fill of the non-rightmost leaves %.1f %%", len(fills), mean)
	return mean
}

// TestRangeSplitInterleavedRuns is the KEY_BY_ID regression of task 3528:
// interleaved 127-id runs must leave the leaves near the bulk-load leaf fill
// (a 50/50 split leaves them about 57 % full).
func TestRangeSplitInterleavedRuns(t *testing.T) {
	const minFill = 85
	h := newHarness(t, harnessOpts{})
	tr := h.sysTree(testCtx(t, 30*time.Second), TreeKeyByID)
	value := make([]byte, 16)
	be := func(k uint64) []byte { return binary.BigEndian.AppendUint64(nil, k) }
	if mean := insertRuns(t, h, tr, runExtent, be, value, slottedEntrySize(8, 16)+2); mean < minFill {
		t.Errorf("mean leaf fill %.1f %%, want >= %d %%", mean, minFill)
	}
}

// TestRunSplitInterleavedRuns is the ID_BY_KEY regression of task 3528:
// eight writers inserting ascending runs from blocks of 1024 keys must leave
// the leaves fuller than a 50/50 split does (56.2 % with it, 64.8 % with the
// run-tail split; on the real CREATE load 55-57 % -> 70-74 %).
func TestRunSplitInterleavedRuns(t *testing.T) {
	const (
		block   = 1024
		minFill = 62
	)
	h := newHarness(t, harnessOpts{})
	tr := h.sysTree(testCtx(t, 30*time.Second), TreeIDByKey)
	value := make([]byte, 16)
	be := func(k uint64) []byte { return binary.BigEndian.AppendUint64(nil, k) }
	if mean := insertRuns(t, h, tr, block, be, value, slottedEntrySize(8, 16)+2); mean < minFill {
		t.Errorf("mean leaf fill %.1f %%, want >= %d %%", mean, minFill)
	}
}

// TestIsSuccessor checks the run adjacency test of both key formats.
func TestIsSuccessor(t *testing.T) {
	be := func(v ...uint64) []byte {
		var b []byte
		for _, x := range v {
			b = binary.BigEndian.AppendUint64(b, x)
		}
		return b
	}
	words := func(v ...uint64) []byte {
		var b []byte
		for _, x := range v {
			b = binary.LittleEndian.AppendUint64(b, x)
		}
		return b
	}
	const maxU = ^uint64(0)
	tests := []struct {
		name      string
		format    KeyFormat
		prev, key []byte
		want      bool
	}{
		{"bytes +1", KeyBytes, be(7), be(8), true},
		{"bytes +2", KeyBytes, be(7), be(9), false},
		{"bytes equal", KeyBytes, be(7), be(7), false},
		{"bytes carry", KeyBytes, be(0xff), be(0x100), true},
		{"bytes two words carry", KeyBytes, be(3, maxU), be(4, 0), true},
		{"bytes overflow", KeyBytes, be(maxU), be(0), false},
		{"bytes short", KeyBytes, []byte{1, 2}, []byte{1, 3}, true},
		{"bytes width differs", KeyBytes, []byte{1}, []byte{1, 0}, false},
		{"bytes too wide", KeyBytes, be(1, 2, 3), be(1, 2, 4), false},
		{"bytes empty", KeyBytes, nil, nil, false},
		{"words +1", KeyWords, words(5), words(6), true},
		{"words leading word differs", KeyWords, words(5, 9), words(6, 10), false},
		{"words +1 last word", KeyWords, words(5, 9), words(5, 10), true},
		{"words carry", KeyWords, words(5, maxU), words(6, 0), true},
		{"words overflow", KeyWords, words(maxU), words(0), false},
		{"words +2", KeyWords, words(5), words(7), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tr := &Tree{desc: Descriptor{KeyFormat: tc.format}}
			if got := tr.isSuccessor(tc.prev, tc.key); got != tc.want {
				t.Fatalf("isSuccessor(%x, %x) = %v, want %v", tc.prev, tc.key, got, tc.want)
			}
		})
	}
}

// BenchmarkInsertDenseTrees inserts b.N 8-byte big-endian keys into KEY_BY_ID
// and ID_BY_KEY in ascending, interleaved-run (8 streams, 127-id extents) or
// scrambled order, and reports leaf pages per thousand keys and the mean leaf
// fill (task 3528).
func BenchmarkInsertDenseTrees(b *testing.B) {
	for _, tree := range []struct {
		name string
		id   uint32
	}{{"keybyid", TreeKeyByID}, {"idbykey", TreeIDByKey}} {
		for _, order := range []string{"ascending", "runs", "random"} {
			b.Run(tree.name+"/"+order, func(b *testing.B) {
				ctx := testCtx(b, 10*time.Minute)
				h := newHarness(b, harnessOpts{frames: 4096})
				tr := h.sysTree(ctx, tree.id)
				lg := h.leafLogger()
				value := make([]byte, 16)
				var keys []uint64
				if order == "runs" {
					keys = interleavedRunKeys((b.N+runStreams*runExtent-1)/(runStreams*runExtent), runExtent)[:b.N]
				}
				var kb [8]byte
				b.ReportAllocs()
				b.ResetTimer()
				for i := range b.N {
					k := uint64(i) + 1
					switch order {
					case "runs":
						k = keys[i]
					case "random":
						k *= 0x9E3779B97F4A7C15 // a bijection of uint64: distinct, scrambled keys
					}
					binary.BigEndian.PutUint64(kb[:], k)
					if err := tr.Insert(ctx, Entry{Key: kb[:], Value: value}, lg); err != nil {
						b.Fatalf("insert %d: %v", i, err)
					}
				}
				b.StopTimer()
				fills := leafFills(ctx, b, h, tr)
				total := 0
				for _, u := range fills {
					total += u
				}
				b.ReportMetric(1000*float64(len(fills))/float64(b.N), "leaves/kkey")
				b.ReportMetric(100*float64(total)/float64(len(fills)*bodyBytes), "leaf-fill-%")
			})
		}
	}
}
