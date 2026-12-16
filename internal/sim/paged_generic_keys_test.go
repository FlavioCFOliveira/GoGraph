package sim

// paged_generic_keys_test.go — generic node keys, every weight encoding, and
// the write-side size limits of the paged engine (sprint 382 task 3514;
// replaces the deleted codec-matrix and oversize-transaction families, D561).
//
// TestSimPagedGenericKeys stores each key codec and each weight encoding
// through a commit, a checkpoint, a second commit, a host crash and recovery,
// then a clean close and reopen, and requires every key and weight back
// bit-exactly: the key through the user-key map in both directions, the
// weight as the raw bytes the relationship record holds and as the value the
// engine decodes for a neighbour walk (floats compared by their bits, so NaN
// payloads and -0 count).
//
// TestSimPagedTxLimits drives one transaction past the per-transaction undo
// limit and one past the undo space limit: each is refused whole with its
// typed error, leaves nothing visible, and the store keeps the last
// acknowledged state across a crash.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/goleak"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// simBinKey is a composite key stored through txn.NewBinaryMarshalerCodec.
type simBinKey struct {
	name string
	id   uint32
}

func (k *simBinKey) MarshalBinary() ([]byte, error) {
	b := binary.LittleEndian.AppendUint32(nil, k.id)
	return append(b, k.name...), nil
}

func (k *simBinKey) UnmarshalBinary(b []byte) error {
	if len(b) < 4 {
		return errors.New("simBinKey: short encoding")
	}
	k.id, k.name = binary.LittleEndian.Uint32(b), string(b[4:])
	return nil
}

// simBinWeight is a variable-length weight stored through
// txn.NewBinaryMarshalerWeightCodec (the codec encoding).
type simBinWeight struct {
	tag  string
	cost int64
}

func (w *simBinWeight) MarshalBinary() ([]byte, error) {
	b := binary.LittleEndian.AppendUint64(nil, uint64(w.cost)) //nolint:gosec // G115: bit-preserving reinterpretation
	return append(b, w.tag...), nil
}

func (w *simBinWeight) UnmarshalBinary(b []byte) error {
	if len(b) < 8 {
		return errors.New("simBinWeight: short encoding")
	}
	w.cost, w.tag = int64(binary.LittleEndian.Uint64(b)), string(b[8:]) //nolint:gosec // G115: bit-preserving reinterpretation
	return nil
}

// genericCase is one store of the matrix: its key codec and keys, its weight
// codec (nil: weightless) and weights, the weight copy mode, and the bit-exact
// weight comparison.
type genericCase[N comparable, W any] struct {
	codec   txn.Codec[N]
	wcodec  txn.WeightCodec[W]
	keys    []N
	weights []W
	copy    record.WeightCopy
	same    func(a, b W) bool
}

func floatSame(a, b float64) bool { return math.Float64bits(a) == math.Float64bits(b) }

// simFloatWeights are the float64 weights whose bits must survive: NaN
// payloads, both zeros, both infinities, the extremes.
var simFloatWeights = []float64{
	math.Float64frombits(0x7ff8_0000_dead_beef), math.Float64frombits(0x7ff0_0000_0000_0001),
	math.Copysign(0, -1), 0, math.Inf(1), math.Inf(-1), math.SmallestNonzeroFloat64, math.MaxFloat64, -1.5,
}

// runGeneric runs one matrix row.
func runGeneric[N comparable, W any](t *testing.T, seed uint64, c genericCase[N, W]) {
	t.Helper()
	ctx := t.Context()
	var rec record.WeightEncoder[W]
	if c.wcodec != nil {
		rec = c.wcodec
	}
	enc, err := record.DetectWeightEncoding[W](rec, c.copy)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("weight encoding %+v", enc)
	d := NewSimDisk(NewSeed(seed^diskSeedMix), 0)
	if err := CreatePagedStore(ctx, d, simPagedDir, enc); err != nil {
		t.Fatal(err)
	}
	cfg := paged.Config[N, W]{Codec: c.codec, WeightCodec: c.wcodec, Weightless: c.wcodec == nil}
	base := simPagedBase()
	base.WeightCopy = c.copy
	open := func() *paged.Graph[N, W] {
		t.Helper()
		g, err := OpenSimPaged(ctx, d, simPagedDir, cfg, base)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		t.Cleanup(func() {
			cctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			_ = g.Close(cctx) // cleanup after a failure: the failure is the report
		})
		return g
	}
	weightAt := func(i int) W {
		if len(c.weights) == 0 {
			var zero W
			return zero
		}
		return c.weights[i%len(c.weights)]
	}
	// rel i runs keys[i] -> keys[(i+1) % n] with weightAt(i); each batch
	// creates its nodes and every ring edge whose endpoints then exist.
	ids := make([]uint64, len(c.keys))
	relDone := make([]bool, len(c.keys))
	write := func(g *paged.Graph[N, W], lo, hi int) {
		t.Helper()
		if err := g.Update(ctx, func(tx *paged.Tx[N, W]) error {
			for i := lo; i < hi; i++ {
				id, created, err := tx.CreateKeyedNode(ctx, c.keys[i], []string{"K"}, nil)
				if err != nil || !created {
					return fmt.Errorf("create key %v: created %v: %w", c.keys[i], created, err)
				}
				ids[i] = id
			}
			for i := range c.keys {
				j := (i + 1) % len(c.keys)
				if relDone[i] || ids[i] == 0 || ids[j] == 0 {
					continue
				}
				if _, err := tx.CreateRel(ctx, ids[i], ids[j], "W", weightAt(i), nil); err != nil {
					return fmt.Errorf("rel %d: %w", i, err)
				}
				relDone[i] = true
			}
			return nil
		}); err != nil {
			t.Fatalf("commit: %v", err)
		}
	}
	g := open()
	half := len(c.keys) / 2
	write(g, 0, half)
	if err := g.Components().Checkpoint.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	write(g, half, len(c.keys))
	d.CrashHost()
	{
		cctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		_ = g.Close(cctx) // the store's I/O is dead: an error is the expected outcome
		cancel()
	}
	for _, phase := range []string{"after crash recovery", "after a clean reopen"} {
		g = open()
		verifyGeneric(t, phase, g, c, weightAt)
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err := g.Close(cctx)
		cancel()
		if err != nil {
			t.Fatalf("close %s: %v", phase, err)
		}
	}
}

// verifyGeneric checks every key and weight of the ring in g.
func verifyGeneric[N comparable, W any](t *testing.T, phase string, g *paged.Graph[N, W], c genericCase[N, W], weightAt func(int) W) {
	t.Helper()
	ctx := t.Context()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // read-only transaction
	index := make(map[uint64]int, len(c.keys))
	for i, k := range c.keys {
		id, ok, err := tx.NodeID(ctx, k)
		if err != nil || !ok {
			t.Fatalf("%s: key %v not found (err %v)", phase, k, err)
		}
		back, ok, err := tx.NodeKey(ctx, id)
		if err != nil || !ok || back != k {
			t.Fatalf("%s: node %d key %v, want %v (ok %v, err %v)", phase, id, back, k, ok, err)
		}
		index[id] = i
	}
	rc := g.Kernel().RelCursor()
	defer rc.Close()
	rc.Scan(ctx, tx.Snapshot(), 0, 0)
	seen := 0
	for rc.Next() {
		i, ok := index[rc.Source()]
		if !ok || index[rc.Target()] != (i+1)%len(c.keys) {
			t.Fatalf("%s: relationship %d runs %d -> %d, not a ring edge", phase, rc.ID(), rc.Source(), rc.Target())
		}
		raw := rc.Weight()
		if c.wcodec == nil {
			if len(raw) != 0 {
				t.Fatalf("%s: weightless store holds %d weight bytes", phase, len(raw))
			}
		} else {
			want, err := c.wcodec.Encode(nil, weightAt(i))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(raw, want) {
				t.Fatalf("%s: relationship %d weight bytes %x, want %x", phase, i, raw, want)
			}
		}
		seen++
	}
	if err := rc.Err(); err != nil {
		t.Fatal(err)
	}
	if seen != len(c.keys) {
		t.Fatalf("%s: %d relationships, want %d", phase, seen, len(c.keys))
	}
	if c.wcodec == nil {
		return
	}
	v, err := g.View(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer v.Close()
	for i, k := range c.keys {
		n := 0
		for nb, w := range v.Neighbours(ctx, k) {
			if nb != c.keys[(i+1)%len(c.keys)] || !c.same(w, weightAt(i)) {
				t.Fatalf("%s: neighbour of %v = %v weight %v, want %v weight %v", phase, k, nb, w, c.keys[(i+1)%len(c.keys)], weightAt(i))
			}
			n++
		}
		if n != 1 {
			t.Fatalf("%s: %v has %d neighbours, want 1", phase, k, n)
		}
	}
	if err := v.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestSimPagedGenericKeys(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) }) // registered first: runs after every store's cleanup
	f64 := txn.NewFloat64WeightCodec()
	longKey := strings.Repeat("k", 1024)
	rows := []struct {
		name string
		run  func(t *testing.T)
	}{
		{"key string / weight float64", func(t *testing.T) {
			runGeneric(t, 1, genericCase[string, float64]{codec: txn.NewStringCodec(), wcodec: f64,
				keys: []string{"a", "ç日本", "\x00\xff", longKey, "z"}, weights: simFloatWeights, same: floatSame})
		}},
		{"key int / weight float64", func(t *testing.T) {
			runGeneric(t, 2, genericCase[int, float64]{codec: txn.NewIntCodec(), wcodec: f64,
				keys: []int{math.MinInt, -1, 0, 1, math.MaxInt}, weights: simFloatWeights, same: floatSame})
		}},
		{"key int32 / weight float64", func(t *testing.T) {
			runGeneric(t, 3, genericCase[int32, float64]{codec: txn.NewInt32Codec(), wcodec: f64,
				keys: []int32{math.MinInt32, -1, 0, 1, math.MaxInt32}, weights: simFloatWeights, same: floatSame})
		}},
		{"key int64 / weight float64", func(t *testing.T) {
			runGeneric(t, 4, genericCase[int64, float64]{codec: txn.NewInt64Codec(), wcodec: f64,
				keys: []int64{math.MinInt64, -1 << 53, 0, 1 << 53, math.MaxInt64}, weights: simFloatWeights, same: floatSame})
		}},
		{"key uint64 / weight float64", func(t *testing.T) {
			runGeneric(t, 5, genericCase[uint64, float64]{codec: txn.NewUint64Codec(), wcodec: f64,
				keys: []uint64{0, 1, 1 << 63, math.MaxUint64 - 1, math.MaxUint64}, weights: simFloatWeights, same: floatSame})
		}},
		{"key UUID / weight float64", func(t *testing.T) {
			var ones [16]byte
			for i := range ones {
				ones[i] = 0xff
			}
			runGeneric(t, 6, genericCase[[16]byte, float64]{codec: txn.NewUUIDCodec(), wcodec: f64,
				keys:    [][16]byte{{}, ones, {0x12, 0x34, 0x56, 0x78, 0x9a, 0xbc, 0xde, 0xf0, 0x0f, 0xed, 0xcb, 0xa9, 0x87, 0x65, 0x43, 0x21}},
				weights: simFloatWeights, same: floatSame})
		}},
		{"key BinaryMarshaler / weight float64", func(t *testing.T) {
			runGeneric(t, 7, genericCase[simBinKey, float64]{codec: txn.NewBinaryMarshalerCodec[simBinKey, *simBinKey](), wcodec: f64,
				keys:    []simBinKey{{"", 0}, {"a", 1}, {"a", 2}, {"ç", math.MaxUint32}},
				weights: simFloatWeights, same: floatSame})
		}},
		{"key string / weightless", func(t *testing.T) {
			runGeneric(t, 8, genericCase[string, float64]{codec: txn.NewStringCodec(),
				keys: []string{"a", "b", "c", "d"}, same: floatSame})
		}},
		{"key string / weight int64 (fixed, copied)", func(t *testing.T) {
			runGeneric(t, 9, genericCase[string, int64]{codec: txn.NewStringCodec(), wcodec: txn.NewInt64WeightCodec(),
				keys: []string{"a", "b", "c", "d", "e"}, weights: []int64{math.MinInt64, -1, 0, 1, math.MaxInt64},
				same: func(a, b int64) bool { return a == b }})
		}},
		{"key string / weight float64 (fixed, not copied)", func(t *testing.T) {
			runGeneric(t, 10, genericCase[string, float64]{codec: txn.NewStringCodec(), wcodec: f64, copy: record.WeightCopyOff,
				keys: []string{"a", "b", "c", "d", "e"}, weights: simFloatWeights, same: floatSame})
		}},
		{"key string / weight BinaryMarshaler (codec)", func(t *testing.T) {
			runGeneric(t, 11, genericCase[string, simBinWeight]{codec: txn.NewStringCodec(),
				wcodec:  txn.NewBinaryMarshalerWeightCodec[simBinWeight, *simBinWeight](),
				keys:    []string{"a", "b", "c", "d"},
				weights: []simBinWeight{{"", math.MinInt64}, {"x", 0}, {strings.Repeat("w", 3000), 7}, {"ç", -1}},
				same:    func(a, b simBinWeight) bool { return a == b }})
		}},
	}
	for _, r := range rows {
		t.Run(r.name, r.run)
	}
}

func TestSimPagedTxLimits(t *testing.T) {
	ignore := goleak.IgnoreCurrent()
	t.Cleanup(func() { goleak.VerifyNone(t, ignore) }) // registered first: runs after every store's cleanup
	// big keeps each value inline in the property block (below BigValueBytes),
	// so a rewrite logs the whole old block as undo.
	const big = 900
	open := func(t *testing.T, d *SimDisk, o func(*paged.Options)) *simPGraph {
		t.Helper()
		base := simPagedBase()
		o(base)
		return openSimPagedWith(t, d, base)
	}
	// seed creates n keyed nodes with a big string property, 8 per commit.
	seed := func(t *testing.T, w *simWorkload, n int) {
		t.Helper()
		for lo := 0; lo < n; lo += 8 {
			next := w.m.clone()
			if err := w.g.Update(t.Context(), func(tx *paged.Tx[string, float64]) error {
				for i := lo; i < min(lo+8, n); i++ {
					key := fmt.Sprintf("n%03d", i)
					props := map[string]lpg.PropertyValue{"s": lpg.StringValue(strings.Repeat("a", big))}
					id, _, err := tx.CreateKeyedNode(t.Context(), key, []string{"A"}, []paged.Property{{Key: "s", Value: props["s"]}})
					if err != nil {
						return err
					}
					next.nodes[key] = &simMNode{id: id, labels: map[string]bool{"A": true}, props: props}
				}
				return nil
			}); err != nil {
				t.Fatalf("seed: %v", err)
			}
			w.m = next
		}
	}
	// rewriteAll sets every node's string to fill repeated, in one
	// transaction; a value equal to the current one is a no-op that writes no
	// undo, so callers vary fill.
	rewriteAll := func(ctx context.Context, w *simWorkload, fill string) error {
		return w.g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			for _, k := range slices.Sorted(maps.Keys(w.m.nodes)) {
				if err := tx.SetNodeProperty(ctx, w.m.nodes[k].id, "s", lpg.StringValue(strings.Repeat(fill, big))); err != nil {
					return err
				}
			}
			return nil
		})
	}

	t.Run("per-transaction undo limit", func(t *testing.T) {
		const limit = 32 << 10
		d := NewSimDisk(NewSeed(51^diskSeedMix), 0)
		if err := CreatePagedStore(t.Context(), d, simPagedDir, pagefile.WeightEncoding{Kind: pagefile.WeightNone}); err != nil {
			t.Fatal(err)
		}
		limits := func(o *paged.Options) { o.MaxTxUndoBytes = limit }
		w := &simWorkload{g: open(t, d, limits), m: &simModel{nodes: map[string]*simMNode{}, rels: map[string]bool{}}, seed: NewSeed(51)}
		seed(t, w, 64) // one rewrite of all 64 strings needs about 64 KiB of undo
		err := rewriteAll(t.Context(), w, "b")
		if !errors.Is(err, undo.ErrTxUndoLimit) {
			t.Fatalf("a transaction over the %d-byte undo limit: %v, want ErrTxUndoLimit", limit, err)
		}
		checkSimGraph(t, w.g, w.m)
		w.commit(t, 2) // the store keeps accepting transactions under the limit
		d.CrashHost()
		closeCrashed(t, w.g)
		w.g = open(t, d, limits)
		checkSimGraph(t, w.g, w.m)
		closeClean(t, w.g)
	})

	t.Run("undo space limit", func(t *testing.T) {
		const space = 256 << 10
		d := NewSimDisk(NewSeed(52^diskSeedMix), 0)
		if err := CreatePagedStore(t.Context(), d, simPagedDir, pagefile.WeightEncoding{Kind: pagefile.WeightNone}); err != nil {
			t.Fatal(err)
		}
		limits := func(o *paged.Options) {
			o.UndoSpaceLimit = space
			o.MaxTxUndoBytes = space
			o.UndoRetentionBytes = 1 << 40 // the reader below is never revoked
		}
		w := &simWorkload{g: open(t, d, limits), m: &simModel{nodes: map[string]*simMNode{}, rels: map[string]bool{}}, seed: NewSeed(52)}
		seed(t, w, 32)
		reader, err := w.g.Begin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = reader.Rollback(context.Background()) }) // ends the reader if the test fails first
		// Every rewrite keeps its undo while the reader holds its snapshot:
		// the live undo space grows until a new writer is refused.
		var refused error
		for i := range 64 {
			fill := string(rune('c' + i%20))
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			err := rewriteAll(ctx, w, fill)
			cancel()
			if err != nil {
				refused = err
				break
			}
			// Acknowledged: the model follows.
			for _, n := range w.m.nodes {
				n.props["s"] = lpg.StringValue(strings.Repeat(fill, big))
			}
		}
		if !errors.Is(refused, undo.ErrUndoSpace) {
			t.Fatalf("writers under a full undo space: %v, want ErrUndoSpace (stats %+v)", refused, w.g.Components().Undo.SpaceStats())
		}
		checkSimGraph(t, w.g, w.m)
		if err := reader.Rollback(t.Context()); err != nil {
			t.Fatal(err)
		}
		// With the reader gone purge frees the space and writers are admitted.
		deadline := time.Now().Add(20 * time.Second)
		for w.tryCommit(t) != nil {
			if time.Now().After(deadline) {
				t.Fatalf("no writer admitted after the reader ended (stats %+v)", w.g.Components().Undo.SpaceStats())
			}
			time.Sleep(10 * time.Millisecond)
		}
		d.CrashHost()
		closeCrashed(t, w.g)
		w.g = open(t, d, limits)
		checkSimGraph(t, w.g, w.m)
		closeClean(t, w.g)
	})
}
