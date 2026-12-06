package snapshot

// edgehandles_stream_test.go — the streamed edge-handle writer (rmp #3144)
// serialises records with provisional table indices and rewrites them in place
// to the sorted tables' indices. It must emit the same bytes to a capture sink
// and to a plain writer, and every record must read back with its own labels
// and properties, across chunk boundaries and with a provisional order that
// differs from the sorted one.
//
// Layer: short.

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

func TestWriteEdgeHandles_StreamedRemapRoundTrip(t *testing.T) {
	t.Parallel()
	const handles = 3000
	g := lpg.New[string, float64](adjlist.Config{})
	type want struct {
		label string
		props map[string]int64
	}
	byHandle := make(map[uint64]want, handles)
	for i := range handles {
		src, dst := fmt.Sprintf("s%03d", i%97), fmt.Sprintf("d%03d", i%89)
		h, err := g.AddEdgeH(src, dst, 1)
		if err != nil {
			t.Fatal(err)
		}
		// First-seen order is DESCENDING, so every provisional index differs
		// from its sorted index and the in-place rewrite does real work.
		label := fmt.Sprintf("L%04d", handles-i)
		if err := g.SetEdgeLabelByHandle(src, dst, h, label); err != nil {
			t.Fatal(err)
		}
		props := map[string]int64{fmt.Sprintf("k%04d", handles-i): int64(i), "common": int64(-i)}
		for k, v := range props {
			if err := g.SetEdgePropertyByHandle(src, dst, h, k, lpg.Int64Value(v)); err != nil {
				t.Fatal(err)
			}
		}
		byHandle[h] = want{label: label, props: props}
	}

	var sink chunkSink
	size, crc, emitted, err := WriteEdgeHandles(&sink, g, nil)
	if err != nil || !emitted {
		t.Fatalf("WriteEdgeHandles to a chunk sink: emitted=%v err=%v", emitted, err)
	}
	viaSink := sink.bytes()
	var buf bytes.Buffer
	size2, crc2, _, err := WriteEdgeHandles(&buf, g, nil)
	if err != nil {
		t.Fatal(err)
	}
	if size != size2 || crc != crc2 || !bytes.Equal(viaSink, buf.Bytes()) || int64(len(viaSink)) != size {
		t.Fatalf("chunk sink and plain writer disagree: size %d/%d crc %08x/%08x len %d/%d",
			size, size2, crc, crc2, len(viaSink), buf.Len())
	}
	// The uncompressed body is serialised into chunks of chunkSinkFirst bytes
	// doubling; a payload above three times that spans at least three, so the
	// in-place rewrite crosses chunk boundaries.
	if n := len(ehPayload(t, viaSink)); n <= 3*chunkSinkFirst {
		t.Fatalf("payload of %d B spans fewer than three body chunks; the fixture must cross chunk boundaries", n)
	}

	rb, err := ReadEdgeHandles(bytes.NewReader(viaSink))
	if err != nil {
		t.Fatalf("ReadEdgeHandles: %v", err)
	}
	if len(rb.Records) != handles {
		t.Fatalf("records = %d, want %d", len(rb.Records), handles)
	}
	for _, rec := range rb.Records {
		w, ok := byHandle[rec.Handle]
		if !ok {
			t.Fatalf("unexpected handle %d", rec.Handle)
		}
		if len(rec.Labels) != 1 || rec.Labels[0] != w.label {
			t.Fatalf("handle %d labels = %v, want [%s]", rec.Handle, rec.Labels, w.label)
		}
		if len(rec.Properties) != len(w.props) {
			t.Fatalf("handle %d props = %v, want %v", rec.Handle, rec.Properties, w.props)
		}
		for k, v := range w.props {
			if got, _ := rec.Properties[k].Int64(); got != v {
				t.Fatalf("handle %d prop %s = %v, want %d", rec.Handle, k, rec.Properties[k], v)
			}
		}
	}
}
