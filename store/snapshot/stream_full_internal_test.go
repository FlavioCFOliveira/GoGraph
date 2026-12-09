package snapshot

// stream_full_internal_test.go — rmp #3303: the pieces of the streamed one-shot
// writer that the byte-identity tests in stream_full_test.go reach only
// indirectly.
//
// Layer: short.

import (
	"bytes"
	"context"
	"errors"
	"hash/crc32"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// TestCRC32Combine checks the combine against a direct CRC32C of the
// concatenation, for empty, short and multi-kilobyte halves.
func TestCRC32Combine(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewPCG(3303, 1)) //nolint:gosec // G404: deterministic test data, not a secret
	lens := []int{0, 1, 3, 7, 8, 9, 63, 64, 65, 1000, 4096, 70001}
	for _, la := range lens {
		for _, lb := range lens {
			a, b := make([]byte, la), make([]byte, lb)
			for i := range a {
				a[i] = byte(r.Uint32())
			}
			for i := range b {
				b[i] = byte(r.Uint32())
			}
			want := crc32.Checksum(append(append([]byte{}, a...), b...), castagnoli)
			got := crc32Combine(crc32.Checksum(a, castagnoli), crc32.Checksum(b, castagnoli), int64(lb))
			if got != want {
				t.Fatalf("crc32Combine(len %d, len %d) = %08x, want %08x", la, lb, got, want)
			}
		}
	}
}

// propsGraph is a string-keyed graph with node and edge properties on n nodes.
func propsGraph(t *testing.T, n int) *lpg.Graph[string, int64] {
	t.Helper()
	g := lpg.New[string, int64](adjlist.Config{})
	for i := range n {
		k := "n" + strconv.Itoa(i)
		if err := g.SetNodeProperty(k, "id", lpg.Int64Value(int64(i))); err != nil {
			t.Fatal(err)
		}
		if err := g.SetNodeLabel(k, "N"); err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			src := "n" + strconv.Itoa(i-1)
			if err := g.AddEdge(src, k, 1); err != nil {
				t.Fatal(err)
			}
			if err := g.SetEdgeProperty(src, k, "w", lpg.StringValue("x"+k)); err != nil {
				t.Fatal(err)
			}
		}
	}
	return g
}

// writePropsToFile runs writePropertiesFile into a fresh file and returns the
// file's bytes with the writer's size and CRC.
func writePropsToFile(t *testing.T, g *lpg.Graph[string, int64], snapKeys func(*lpg.PropertyKeyRegistry) []string, bufSize int) ([]byte, int64, uint32) {
	t.Helper()
	p := filepath.Join(t.TempDir(), PropertiesFile)
	f, err := createSnapshotFile(p)
	if err != nil {
		t.Fatal(err)
	}
	size, crc, err := writePropertiesFile(f, g, nil, snapKeys, newPropValueArena, bufSize, false, nil)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p) //nolint:gosec // test temp dir
	if err != nil {
		t.Fatal(err)
	}
	return b, size, crc
}

// TestWritePropertiesFile_MatchesBufferedWriter compares the in-place writer
// with the buffered one at several staging-buffer sizes, including one smaller
// than a record, and checks its reported size and CRC against the bytes.
func TestWritePropertiesFile_MatchesBufferedWriter(t *testing.T) {
	t.Parallel()
	g := propsGraph(t, 2500)
	var want bytes.Buffer
	wsize, wcrc, err := writeProperties(&want, g, nil, snapshotPropertyKeys, newPropValueArena, componentBufMax)
	if err != nil {
		t.Fatal(err)
	}
	for _, bs := range []int{16, componentBufMin, componentBufMax} {
		got, size, crc := writePropsToFile(t, g, snapshotPropertyKeys, bs)
		if !bytes.Equal(got, want.Bytes()) {
			t.Fatalf("bufSize %d: in-place writer wrote %d bytes, buffered writer %d, contents differ", bs, len(got), want.Len())
		}
		if size != wsize || crc != wcrc || crc != crc32.Checksum(got, castagnoli) || size != int64(len(got)) {
			t.Fatalf("bufSize %d: (size, crc) = (%d, %08x), want (%d, %08x)", bs, size, crc, wsize, wcrc)
		}
	}
}

// TestWritePropertiesFile_RegistryRaceRestartsFile drives the registry-race
// retry: the first key snapshot misses a key, the walk refuses it, and the
// writer must restart the file from offset 0 so nothing of the failed attempt
// survives.
func TestWritePropertiesFile_RegistryRaceRestartsFile(t *testing.T) {
	t.Parallel()
	g := propsGraph(t, 50)
	var want bytes.Buffer
	if _, _, err := writeProperties(&want, g, nil, snapshotPropertyKeys, newPropValueArena, componentBufMax); err != nil {
		t.Fatal(err)
	}
	calls := 0
	stale := func(r *lpg.PropertyKeyRegistry) []string {
		calls++
		keys := snapshotPropertyKeys(r)
		if calls == 1 {
			return keys[1:] // the node walk meets "id", which this table lacks
		}
		return keys
	}
	got, _, crc := writePropsToFile(t, g, stale, componentBufMin)
	if calls != 2 {
		t.Fatalf("key table snapshotted %d times, want 2 (one race, one retry)", calls)
	}
	if !bytes.Equal(got, want.Bytes()) || crc != crc32.Checksum(got, castagnoli) {
		t.Fatalf("after the retry the file holds %d bytes, want the buffered writer's %d", len(got), want.Len())
	}
}

// TestComponentWalks_PollCancellation proves each graph walk polls its context:
// with an already-cancelled context and a sink that never fails, every walk
// returns context.Canceled on its own.
func TestComponentWalks_PollCancellation(t *testing.T) {
	t.Parallel()
	g := propsGraph(t, 3*cancelPollEvery)
	hg := lpg.New[string, int64](adjlist.Config{})
	for i := range 2 * cancelPollEvery {
		src, dst := "h"+strconv.Itoa(i), "h"+strconv.Itoa(i+1)
		h, err := hg.AddEdgeH(src, dst, 1)
		if err != nil {
			t.Fatal(err)
		}
		if err := hg.SetEdgeLabelByHandle(src, dst, h, "R"); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cases := map[string]func(cp *cancelPoll) error{
		"labels": func(cp *cancelPoll) error {
			_, _, err := writeLabels(io.Discard, g, nil, snapshotRegistry, componentBufMax, cp)
			return err
		},
		"properties": func(cp *cancelPoll) error {
			_, _, err := writePropertiesSlots(io.Discard, g, nil, snapshotPropertyKeys, newPropValueArena, componentBufMax, false, cp)
			return err
		},
		"node property walk": func(cp *cancelPoll) error {
			return streamNodePropertyRecords(g, nil, snapshotPropertyKeys(g.PropertyKeys()), newPropValueArena(), cp, func(*NodePropertyEntry) error { return nil })
		},
		"edge handles": func(cp *cancelPoll) error {
			_, _, _, err := writeEdgeHandles(io.Discard, hg, nil, cp)
			return err
		},
		"edge property walk": func(cp *cancelPoll) error {
			return streamEdgePropertyRecords(g, nil, snapshotPropertyKeys(g.PropertyKeys()), newPropValueArena(), true, cp, func(*EdgePropertyEntry) error { return nil })
		},
	}
	for name, run := range cases {
		if err := run(nil); err != nil {
			t.Fatalf("%s without a poll: %v", name, err)
		}
		if err := run(newCancelPoll(ctx)); !errors.Is(err, context.Canceled) {
			t.Fatalf("%s with a cancelled context = %v, want context.Canceled", name, err)
		}
	}
	if newCancelPoll(context.Background()) != nil {
		t.Fatal("a context that cannot be cancelled must cost no poll")
	}
}
