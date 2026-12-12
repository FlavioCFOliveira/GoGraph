package wal

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
)

// TestV5CheckpointMainGolden pins the byte layout of CHECKPOINT main data
// (storage format §14.6 as amended by D556): only the streams with a non-zero
// txid sequence high-water are encoded, as (stream u16, high-water u64) pairs
// in ascending stream order after the 24-byte fixed part, so an idle store's
// checkpoint no longer carries 4 096 zero words (task 3499 NOTE 5112).
func TestV5CheckpointMainGolden(t *testing.T) {
	sparse := make([]uint64, maxUndoStreams)
	sparse[1] = 0x2122232425262728
	sparse[maxUndoStreams-1] = 0x3132333435363738
	cases := []struct {
		name string
		m    CheckpointMain
		want string // hex, spaces ignored
	}{
		{
			name: "idle, every high-water zero",
			m:    CheckpointMain{RedoLSN: 64, MaxCommitTS: 3, StreamHighWater: make([]uint64, maxUndoStreams)},
			want: "4000000000000000 0300000000000000 0000 0000 00000000",
		},
		{
			name: "two high-waters, one shard, one ATT entry",
			m: CheckpointMain{
				RedoLSN: 0x0102030405060708, MaxCommitTS: 0x1112131415161718,
				StreamHighWater: sparse,
				CapturePos:      []uint64{0x0102030405060709},
				ATT:             []ATTEntry{{TxID: 0x41, TxHdrPtr: 0x42, LastUndoPtr: 0x43, State: ATTAborting}},
			},
			want: "0807060504030201 1817161514131211 0200 0100 01000000" + // redoLSN, maxCommitTS, hwCount, attShardCount, attEntryCount
				" 0100 2827262524232221" + // stream 1
				" ff0f 3837363534333231" + // stream 4095
				" 0907060504030201" + // capturePos[0]
				" 4100000000000000 4200000000000000 4300000000000000 0000000000000000 02 00 0000 00000000", // ATT entry
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want, err := hex.DecodeString(strings.ReplaceAll(tc.want, " ", ""))
			if err != nil {
				t.Fatal(err)
			}
			got, err := AppendCheckpointMain(nil, &tc.m)
			if err != nil {
				t.Fatalf("AppendCheckpointMain: %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("encoding\n got %x\nwant %x", got, want)
			}
			v, err := DecodeCheckpointMain(want)
			if err != nil {
				t.Fatalf("DecodeCheckpointMain: %v", err)
			}
			n := 0
			for s, hw := range tc.m.StreamHighWater {
				if hw == 0 {
					continue
				}
				if gs, ghw := v.HighWater(n); gs != s || ghw != hw {
					t.Fatalf("entry %d = (%d, %#x), want (%d, %#x)", n, gs, ghw, s, hw)
				}
				n++
			}
			if v.HighWaterCount() != n || v.RedoLSN() != tc.m.RedoLSN || v.MaxCommitTS() != tc.m.MaxCommitTS {
				t.Fatalf("view (%d, %d, %d) differs from the encoded record", v.HighWaterCount(), v.RedoLSN(), v.MaxCommitTS())
			}
		})
	}
}
