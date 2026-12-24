package paged_test

import (
	"context"
	"errors"
	"testing"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestStartFailureThenClose is the regression test of task 3480 (crash
// battery, store/recovery TestPagedRecovery_RedoOverWrittenPages): when Start
// fails before it started any goroutine — the schema load failed — Close must
// release the components as an open that never started, not run the shutdown
// of a started engine. Before the fix Start had marked the components started
// and Close called the never-created stop function: a nil dereference.
func TestStartFailureThenClose(t *testing.T) {
	defer goleak.VerifyNone(t)
	ctx := context.Background()
	dir := t.TempDir()
	w, err := record.DetectWeightEncoding[struct{}](nil, record.WeightCopyDefault)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bulk.Build(ctx, dir, &bulk.Input{Nodes: func(func(*bulk.Node, error) bool) {}},
		bulk.BuildOptions{Weight: w, UnnamedCodecs: true, MemoryBytes: 2 * bulk.MinBuildPageCacheBytes, PageCacheBytes: bulk.MinBuildPageCacheBytes}); err != nil {
		t.Fatalf("create store: %v", err)
	}
	c, err := paged.Assemble(ctx, dir, &paged.Options{Weight: &w, PageCacheBytes: 8 << 20})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := c.Start(cctx); !errors.Is(err, context.Canceled) {
		_ = c.Close(ctx)
		t.Fatalf("Start with a cancelled ctx = %v, want the schema load to fail with context.Canceled", err)
	}
	if err := c.Close(ctx); err != nil {
		t.Fatalf("Close after a failed Start: %v", err)
	}
}
