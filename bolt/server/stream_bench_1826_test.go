package server

// stream_bench_1826_test.go — the A/B evidence for rmp #1825 and #1826: an
// entity-returning PULL and a large scalar PULL through a Bolt session, and the
// heap held halfway through a large PULL. The file uses only API present before
// streaming, so the same file measures the materialised baseline.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strconv"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bolt/packstream"
	"github.com/FlavioCFOliveira/GoGraph/bolt/proto"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// benchPullSession returns a session over eng past HELLO whose RECORDs are
// encoded into buf, as the serve loop's sink encodes them.
func benchPullSession(tb testing.TB, eng *cypher.Engine, buf *bytes.Buffer, onRecord func()) *Session {
	tb.Helper()
	sess := newSession(eng, NoAuthHandler{}, "")
	enc := packstream.NewEncoder(buf)
	sess.setRecordSink(func(rec *proto.Record) error {
		if onRecord != nil {
			onRecord()
		}
		if err := encodeRecordFast(enc, rec.Data); err != nil {
			return err
		}
		if buf.Len() > 1<<20 {
			if err := enc.Flush(); err != nil {
				return err
			}
			buf.Reset()
		}
		return nil
	})
	if _, err := sess.HandleMessage(context.Background(), helloMsg()); err != nil {
		tb.Fatal(err)
	}
	return sess
}

// benchPullAll runs query and pulls every row, failing on any FAILURE.
func benchPullAll(tb testing.TB, sess *Session, query string) {
	ctx := context.Background()
	resp, err := sess.HandleMessage(ctx, &proto.Run{Query: query, Extra: map[string]any{}})
	if err != nil {
		tb.Fatal(err)
	}
	if f, ok := resp[0].(*proto.Failure); ok {
		tb.Fatalf("RUN: %s %s", f.Code, f.Message)
	}
	resp, err = sess.HandleMessage(ctx, &proto.Pull{N: -1, QID: -1})
	if err != nil {
		tb.Fatal(err)
	}
	if f, ok := resp[len(resp)-1].(*proto.Failure); ok {
		tb.Fatalf("PULL: %s %s", f.Code, f.Message)
	}
}

// buildScalarGraph builds n :P nodes with an integer and a 32-byte string.
func buildScalarGraph(tb testing.TB, n int) *lpg.Graph[string, float64] {
	tb.Helper()
	g := lpg.New[string, float64](adjlist.Config{})
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("p%d", i)
		if err := g.AddNode(key); err != nil {
			tb.Fatal(err)
		}
		if err := g.SetNodeLabel(key, "P"); err != nil {
			tb.Fatal(err)
		}
		if err := g.SetNodeProperty(key, "i", lpg.Int64Value(int64(i))); err != nil {
			tb.Fatal(err)
		}
		if err := g.SetNodeProperty(key, "s", lpg.StringValue(fmt.Sprintf("%032d", i))); err != nil {
			tb.Fatal(err)
		}
	}
	return g
}

// BenchmarkBoltPullEntities is #1825's entity-return benchmark: RETURN n over
// 2,000 nodes with two labels and eight properties, every row encoded.
func BenchmarkBoltPullEntities(b *testing.B) {
	eng := cypher.NewEngine(buildWholeNodeGraph(b, 2000, 8))
	var buf bytes.Buffer
	sess := benchPullSession(b, eng, &buf, nil)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchPullAll(b, sess, "MATCH (n:Person) RETURN n")
	}
}

// BenchmarkBoltPullScalarsLarge is #1826's large-result benchmark: two scalar
// columns over 100,000 nodes, every row encoded.
func BenchmarkBoltPullScalarsLarge(b *testing.B) {
	eng := cypher.NewEngine(buildScalarGraph(b, 100_000))
	var buf bytes.Buffer
	sess := benchPullSession(b, eng, &buf, nil)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchPullAll(b, sess, "MATCH (n:P) RETURN n.i AS i, n.s AS s")
	}
}

// TestBoltPullHeapHalfway measures, for #1826, the heap in use halfway through a
// 200,000-row PULL, after a GC, and writes a heap profile taken at that point.
// It runs only when STREAM_HEAPPROF_DIR names the output directory;
// STREAM_HEAPPROF_ROWS overrides the row count.
func TestBoltPullHeapHalfway(t *testing.T) {
	dir := os.Getenv("STREAM_HEAPPROF_DIR")
	if dir == "" {
		t.Skip("set STREAM_HEAPPROF_DIR to run the heap measurement")
	}
	rows := 200_000
	if v, err := strconv.Atoi(os.Getenv("STREAM_HEAPPROF_ROWS")); err == nil && v > 0 {
		rows = v
	}
	eng := cypher.NewEngine(buildScalarGraph(t, rows))
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	var (
		buf  bytes.Buffer
		seen int
		mid  runtime.MemStats
	)
	sess := benchPullSession(t, eng, &buf, func() {
		seen++
		if seen != rows/2 {
			return
		}
		runtime.GC()
		runtime.ReadMemStats(&mid)
		f, err := os.Create(filepath.Join(dir, "heap-halfway.pb.gz")) //nolint:gosec // G304: dir is the operator-supplied output directory of this measurement
		if err != nil {
			t.Fatal(err)
		}
		if err := pprof.WriteHeapProfile(f); err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	})
	benchPullAll(t, sess, "MATCH (n:P) RETURN n.i AS i, n.s AS s")
	if seen != rows {
		t.Fatalf("%d rows pulled, want %d", seen, rows)
	}
	t.Logf("heap in use: before the PULL %d B, halfway %d B, delta %d B",
		before.HeapInuse, mid.HeapInuse, int64(mid.HeapInuse)-int64(before.HeapInuse))
}
