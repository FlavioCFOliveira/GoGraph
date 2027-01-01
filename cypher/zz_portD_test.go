package cypher_test

// zz_portD_test.go — the paged-store helpers of the tests ported from the old
// engine's legacy store and bulk importer (rmp #3532, lane D).

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/lpgtest"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// portDOptions is the codec pair of every [string, float64] paged store these
// tests open, and the small page cache and log buffer of [lpgtest.New]: the
// default ones are 64 MiB and 16 MiB a store.
func portDOptions() store.Options[string, float64] {
	return store.Options[string, float64]{
		Codec:          txn.NewStringCodec(),
		WeightCodec:    txn.NewFloat64WeightCodec(),
		PageCacheBytes: lpgtest.PageCacheBytes,
		WALBufferBytes: wal.MinBufferBytes,
	}
}

// portDOpenErr opens, creating it when absent, the paged store in dir — which
// recovers what an earlier open committed — and the engine over it.
func portDOpenErr(dir string) (*store.Opened[string, float64], *cypher.Engine, error) {
	o, err := store.OpenCtx(context.Background(), dir, portDOptions())
	if err != nil {
		return nil, nil, err
	}
	return o, cypher.NewEngineWithOpened(o), nil
}

// portDOpen is [portDOpenErr] failing tb on error. The caller closes the pair
// with [portDClose] (or registers [portDCloser]).
func portDOpen(tb testing.TB, dir string) (*store.Opened[string, float64], *cypher.Engine) {
	tb.Helper()
	o, eng, err := portDOpenErr(dir)
	if err != nil {
		tb.Fatalf("store.OpenCtx(%s): %v", dir, err)
	}
	return o, eng
}

// portDClose closes eng and then the store o, failing tb on error.
func portDClose(tb testing.TB, o *store.Opened[string, float64], eng *cypher.Engine) {
	tb.Helper()
	if err := errors.Join(eng.Close(), o.Close()); err != nil {
		tb.Fatalf("close store: %v", err)
	}
}

// portDCloser returns an idempotent close of the pair and registers it with
// tb.Cleanup, so the store is closed before its directory is removed even
// when the test stops early.
func portDCloser(tb testing.TB, o *store.Opened[string, float64], eng *cypher.Engine) func() {
	tb.Helper()
	var once sync.Once
	closeFn := func() {
		once.Do(func() {
			if err := errors.Join(eng.Close(), o.Close()); err != nil {
				tb.Errorf("close store: %v", err)
			}
		})
	}
	tb.Cleanup(func() {
		closeFn()
		lpgtest.ForgetCleanups(tb)
	})
	return closeFn
}

// portDOpenTemp opens a fresh paged store in a temporary directory, closed
// when the test ends.
func portDOpenTemp(tb testing.TB) (*store.Opened[string, float64], *cypher.Engine) {
	tb.Helper()
	o, eng := portDOpen(tb, filepath.Join(tb.TempDir(), "store"))
	portDCloser(tb, o, eng)
	return o, eng
}

// portDCheckpoint runs one checkpoint of the paged store o.
func portDCheckpoint(tb testing.TB, o *store.Opened[string, float64]) {
	tb.Helper()
	if err := o.Paged().Components().Checkpoint.RunOnce(context.Background()); err != nil {
		tb.Fatalf("checkpoint: %v", err)
	}
}

// portDBulkNode and portDBulkRel are the input of [portDBulkStore]: a node
// keyed by its user key, and a relationship naming its endpoints by key.
type (
	portDBulkNode struct {
		Key    string
		Labels []string
		Props  map[string]lpg.PropertyValue
	}
	portDBulkRel struct {
		Src, Dst, Type string
		Props          map[string]lpg.PropertyValue
	}
)

// portDBulkProps converts a property map to the bulk builder's form.
func portDBulkProps(m map[string]lpg.PropertyValue) []bulk.Property {
	out := make([]bulk.Property, 0, len(m))
	for k, v := range m {
		out = append(out, bulk.Property{Key: k, Value: v})
	}
	return out
}

// portDBulkStore builds a paged store with store/bulk.Build from nodes and
// rels, opens it, and returns the engine over it; the store is closed when
// the test ends. Every relationship carries the zero weight.
func portDBulkStore(tb testing.TB, nodes []portDBulkNode, rels []portDBulkRel) *cypher.Engine {
	tb.Helper()
	keys, weights := txn.NewStringCodec(), txn.NewFloat64WeightCodec()
	enc, err := record.DetectWeightEncoding[float64](weights, record.WeightCopyDefault)
	if err != nil {
		tb.Fatalf("weight encoding: %v", err)
	}
	ids := make(map[string]uint64, len(nodes))
	for i, n := range nodes {
		ids[n.Key] = uint64(i) + 1 // a bulk.Rel names a node by its position in the stream
	}
	in := &bulk.Input{
		Nodes: func(yield func(*bulk.Node, error) bool) {
			for _, n := range nodes {
				key, err := keys.Encode(nil, n.Key)
				if !yield(&bulk.Node{Key: key, Labels: n.Labels, Props: portDBulkProps(n.Props)}, err) {
					return
				}
			}
		},
		Rels: func(yield func(*bulk.Rel, error) bool) {
			for _, r := range rels {
				w, err := weights.Encode(nil, 0)
				if !yield(&bulk.Rel{Type: r.Type, Weight: w, Props: portDBulkProps(r.Props), Src: ids[r.Src], Dst: ids[r.Dst]}, err) {
					return
				}
			}
		},
	}
	dir := filepath.Join(tb.TempDir(), "store")
	if _, err := bulk.Build(context.Background(), dir, in, bulk.BuildOptions{
		Weight: enc, Codecs: pagefile.CodecNames{Key: codec.Name(keys), Weight: codec.Name(weights)},
		MemoryBytes: 2 * bulk.MinBuildPageCacheBytes, PageCacheBytes: bulk.MinBuildPageCacheBytes,
	}); err != nil {
		tb.Fatalf("bulk.Build: %v", err)
	}
	o, eng := portDOpen(tb, dir)
	portDCloser(tb, o, eng)
	return eng
}

// portDMintInts runs the write q and returns column 0 of every row as an
// integer (a copy of node_key_mint_3015_test.go's mintInts, so these files do
// not depend on another file's port).
func portDMintInts(t *testing.T, eng *cypher.Engine, q string) []int64 {
	t.Helper()
	res, err := eng.RunInTx(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer func() { _ = res.Close() }()
	var out []int64
	for res.Next() {
		v, ok := res.ValueAt(0).(expr.IntegerValue)
		if !ok {
			t.Fatalf("%s: column 0 is %T, want an integer", q, res.ValueAt(0))
		}
		out = append(out, int64(v))
	}
	if err := res.Err(); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return out
}

// portDCollectStrings drains and closes res and returns its rows, keeping only
// the string-valued columns, unquoted (a copy of procs_engine_test.go's
// collectProc).
func portDCollectStrings(t *testing.T, res *cypher.Result) []map[string]string {
	t.Helper()
	defer func() {
		if err := res.Close(); err != nil {
			t.Errorf("result.Close: %v", err)
		}
	}()
	cols := res.Columns()
	var rows []map[string]string
	for res.Next() {
		rec := res.Record()
		row := make(map[string]string, len(cols))
		for _, col := range cols {
			if sv, ok := rec[col].(expr.StringValue); ok {
				row[col] = string(sv)
			}
		}
		rows = append(rows, row)
	}
	if err := res.Err(); err != nil {
		t.Fatalf("result iteration error: %v", err)
	}
	return rows
}

// portDMustRun executes q through the write-capable entry point, drains it,
// and returns a copy of every row, failing the test on any error (a copy of
// conformance_3040_helpers_test.go's mustRun3040).
func portDMustRun(t *testing.T, eng *cypher.Engine, q string) []map[string]expr.Value {
	t.Helper()
	res, err := eng.RunInTxAny(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	var rows []map[string]expr.Value
	for res.Next() {
		rec := res.Record()
		row := make(map[string]expr.Value, len(rec))
		for k, v := range rec {
			ev, ok := v.(expr.Value)
			if !ok {
				t.Fatalf("%s: column %q holds %T, not an expr.Value", q, k, v)
			}
			row[k] = ev
		}
		rows = append(rows, row)
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return rows
}
