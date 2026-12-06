package snapshot

import (
	"path/filepath"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
)

// BenchmarkVerifyPublishedStreamed measures the published-snapshot readback the
// checkpointer runs after every publish ([verifyPublishedWith]), which streams
// properties.bin and edgehandles.bin through [streamedComponent.stream] (rmp
// #3175). "accounts30" is the regime of internal/sim, whose components are a few
// KiB and paid a 256 KiB read buffer each; "accounts50k" has components larger
// than the buffer, so its size is unchanged there.
//
//	go test -run=^$ -bench=BenchmarkVerifyPublishedStreamed -benchmem -count=10 ./store/snapshot/
func BenchmarkVerifyPublishedStreamed(b *testing.B) {
	for _, tc := range []struct {
		name          string
		nodes, degree int
	}{
		{"accounts30", 30, 2},
		{"accounts50k", 50_000, 10},
	} {
		b.Run(tc.name, func(b *testing.B) {
			g := buildPublishBenchLPG(b, tc.nodes, tc.degree)
			cs := csr.BuildFromAdjList(g.AdjList())
			dir := filepath.Join(b.TempDir(), "snap")
			capt, err := CaptureGraph[string, int64](g, cs, nil, nil)
			if err != nil {
				b.Fatalf("CaptureGraph: %v", err)
			}
			if err := WriteCapture(dir, capt, nil, nil); err != nil {
				b.Fatalf("WriteCapture: %v", err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := verifyPublishedWith(osBackend{}, dir); err != nil {
					b.Fatalf("verifyPublishedWith: %v", err)
				}
			}
		})
	}
}
