package main

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"testing"

	"go.uber.org/goleak"
)

// TestMain fails the package when a test leaves a goroutine behind: the paged
// store owns background goroutines (evictor, write-back, purge, checkpointer,
// metrics publisher) that every Close must stop.
func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

// testConfig is the smallest configuration that still proves the claim: 4 000
// papers (8 citations each) whose data pages are many times a 1 MiB serving
// cache, loaded through a 16 MiB load cache, and 100 random reads.
func testConfig() config {
	return config{papers: 4_000, refs: 8, reads: 100, cacheMiB: 1, loadMiB: 16, seed: 1}
}

// TestRun pins the facts that make the run evidence: the store is at least
// minRatio times its cache on disk, the cold random reads faulted pages in and
// evicted others, every value read back equals what the generator wrote, and
// the citation counts are exact.
func TestRun(t *testing.T) {
	cfg := testConfig()
	var buf bytes.Buffer
	if err := run(context.Background(), &buf, cfg); err != nil {
		t.Fatalf("run: %v\n%s", err, buf.String())
	}
	out := buf.String()
	facts := parseFacts(out)
	wantCitations := cfg.refs*cfg.papers - cfg.refs*(cfg.refs+1)/2
	for k, want := range map[string]string{
		"load.papers":             strconv.Itoa(cfg.papers),
		"load.citations":          strconv.Itoa(wantCitations),
		"store.larger_than_cache": "true",
		"read.papers":             strconv.Itoa(cfg.reads),
		"read.mismatches":         "0",
		"read.cache_faulted":      "true",
		"read.cache_evicted":      "true",
	} {
		if got := facts[k]; got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	// Every telemetry line the README documents is emitted.
	for _, p := range []string{
		"# load.cache.faults=", "# store.data_bytes_on_disk=", "# store.data_to_cache_ratio=",
		"# read.cache.faults=", "# read.cache.evictions=", "# read.pages_per_record=", "# mem.heap_alloc=",
	} {
		if !strings.Contains(out, p) {
			t.Errorf("telemetry %q missing from the report", p)
		}
	}
}

// TestDeterministic confirms two runs of one configuration print identical
// fact lines.
func TestDeterministic(t *testing.T) {
	cfg := testConfig()
	cfg.papers, cfg.reads = 800, 20
	var a, b bytes.Buffer
	if err := run(context.Background(), &a, cfg); err != nil {
		t.Fatalf("run a: %v", err)
	}
	if err := run(context.Background(), &b, cfg); err != nil {
		t.Fatalf("run b: %v", err)
	}
	if fa, fb := factLines(a.String()), factLines(b.String()); fa != fb {
		t.Errorf("fact lines differ between runs:\n--- a ---\n%s\n--- b ---\n%s", fa, fb)
	}
}

// TestRunRefusesCacheResidentStore confirms the example fails, rather than
// report an in-cache workload as an out-of-cache one, when the store is not at
// least minRatio times its serving cache.
func TestRunRefusesCacheResidentStore(t *testing.T) {
	cfg := config{papers: 50, refs: 2, reads: 10, cacheMiB: 64, loadMiB: 64, seed: 1}
	err := run(context.Background(), &bytes.Buffer{}, cfg)
	if err == nil || !strings.Contains(err.Error(), "below the") {
		t.Fatalf("run = %v, want the below-ratio refusal", err)
	}
}

// TestRunRejectsBadConfig confirms the boundary validation.
func TestRunRejectsBadConfig(t *testing.T) {
	for _, c := range []config{
		{papers: 1, refs: 8, reads: 1, cacheMiB: 1, loadMiB: 1},
		{papers: 10, refs: 0, reads: 1, cacheMiB: 1, loadMiB: 1},
		{papers: 10, refs: 1, reads: 0, cacheMiB: 1, loadMiB: 1},
		{papers: 10, refs: 1, reads: 1, cacheMiB: 0, loadMiB: 1},
		{papers: 10, refs: 1, reads: 1, cacheMiB: 1, loadMiB: 0},
	} {
		if err := run(context.Background(), &bytes.Buffer{}, c); err == nil {
			t.Errorf("run(%+v) accepted an invalid config", c)
		}
	}
}

// TestRunHonoursCancellation confirms a cancelled context stops the run.
func TestRunHonoursCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := run(ctx, &bytes.Buffer{}, testConfig())
	if err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("run = %v, want context canceled", err)
	}
}

// parseFacts returns the bare "key=value" lines of out.
func parseFacts(out string) map[string]string {
	facts := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		if line == "" || strings.HasPrefix(line, "# ") {
			continue
		}
		if k, v, ok := strings.Cut(line, "="); ok {
			facts[k] = v
		}
	}
	return facts
}

// factLines returns the bare lines of out joined by newlines.
func factLines(out string) string {
	var keep []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if !strings.HasPrefix(line, "# ") {
			keep = append(keep, line)
		}
	}
	return strings.Join(keep, "\n")
}
