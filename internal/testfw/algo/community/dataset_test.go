//go:build soak || nightly

package community_test

import (
	"runtime"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/datasets"
	"github.com/FlavioCFOliveira/GoGraph/search/community"
)

// track logs the wall time and the peak heap of a dataset run when it ends.
// HeapSys never shrinks, so it estimates the largest heap of the process so far.
func track(t *testing.T, name string) {
	t.Helper()
	start := time.Now()
	t.Cleanup(func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		t.Logf("dataset=%s wall=%.1fs peakheap=%dMiB", name, time.Since(start).Seconds(), m.HeapSys>>20)
	})
}

// TestDatasetCDLP compares synchronous label propagation with the Graphalytics
// references.
func TestDatasetCDLP(t *testing.T) {
	testfw.Begin(t)
	for _, name := range []string{"kgs", "dota-league"} {
		t.Run(name, func(t *testing.T) {
			env := testfw.Begin(t)
			datasets.Require(t, env, name)
			track(t, name)
			a, err := datasets.Arcs(t.Context(), env, name)
			must(t, "load", name, err)
			p, err := datasets.Params(name)
			must(t, "parameters", name, err)
			opts, err := datasets.CDLPOptions(&p, a)
			must(t, "options", name, err)
			c, err := a.CSR()
			must(t, "CSR", name, err)
			labels, err := community.LabelPropagationLabelsCtx(t.Context(), c.BuildSymmetric(), opts)
			must(t, "label propagation", name, err)
			ref, err := datasets.Reference(name, datasets.AlgoCDLP)
			must(t, "reference", name, err)
			must(t, "CDLP", name, datasets.ExactMatch(datasets.CDLPLabels(labels, a), ref.Ints))
			t.Logf("%d ids, %d edges, %d iterations", a.N, a.Len(), p.CDLPIterations)
		})
	}
}
