package cypher_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// failingFS3999 fails every page write while it is armed.
type failingFS3999 struct {
	pagefile.FS
	armed atomic.Bool
}

type failingFile3999 struct {
	pagefile.File
	fs *failingFS3999
}

func (f *failingFS3999) OpenFile(p string, flag int, m pagefile.IOMode) (pagefile.File, error) {
	x, err := f.FS.OpenFile(p, flag, m)
	if err != nil {
		return nil, err
	}
	return &failingFile3999{x, f}, nil
}

func (f *failingFile3999) WriteAt(p []byte, off int64) (int, error) {
	if f.fs.armed.Load() {
		return 0, syscall.EIO
	}
	return f.File.WriteAt(p, off)
}

// TestStoppedStore_3999: after a failed page write stops the store, every write and every
// commit fails with an error that matches lpg.ErrStoreUnavailable and not lpg.ErrClosed;
// a read answers or fails so too. Closed afterwards, the store reports both.
func TestStoppedStore_3999(t *testing.T) {
	testfw.Begin(t).Parallel()
	ctx := t.Context()
	fs := &failingFS3999{FS: pagefile.NewOSFS(nil)}
	o, err := store.OpenPagedCtx(ctx, filepath.Join(t.TempDir(), "db"),
		store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()},
		&paged.Options{FS: fs, PageCacheBytes: 4 << 20})
	if err != nil {
		t.Fatal(err)
	}
	eng := cypher.NewEngineWithOpened(o)
	run3999(t, eng, "UNWIND range(1, 300) AS i CREATE (:P {id: i, s: 'v' + toString(i)})-[:R {w: i}]->(:Q {id: i})")
	write, err := eng.BeginTx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := drain3999(write.Exec("CREATE (:W)", nil)); err != nil {
		t.Fatal(err)
	}
	fs.armed.Store(true)
	_ = o.Paged().Components().Checkpoint.RunOnce(ctx) // its write-back stops the store

	stopped := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, lpg.ErrStoreUnavailable) || errors.Is(err, lpg.ErrClosed) {
			t.Errorf("%s: %v, want an error matching lpg.ErrStoreUnavailable only", name, err)
		}
	}
	stopped("commit of an open transaction", write.Commit())
	for _, q := range []string{"CREATE (:P)", "MATCH (n:P) SET n.x = 1", "CREATE INDEX x FOR (n:P) ON (n.s)", "MATCH (n:Q) DETACH DELETE n"} {
		stopped(q, drain3999(eng.RunInTx(ctx, q, nil)))
	}
	_, err = eng.BeginTx(ctx)
	stopped("BeginTx", err)
	for _, q := range reads3999 {
		if err := drain3999(eng.Run(ctx, q, nil)); err != nil {
			stopped(q, err)
		}
	}
	_ = o.CloseCtx(context.Background()) // it reports the failure
	for _, q := range reads3999 {
		if err := drain3999(eng.Run(ctx, q, nil)); !errors.Is(err, lpg.ErrClosed) || !errors.Is(err, lpg.ErrStoreUnavailable) {
			t.Errorf("%s on the closed store: %v, want both states", q, err)
		}
	}
}
