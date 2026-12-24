package txn_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/randgen"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
	stxn "github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/txn/pagedcommit"
)

// bufStore is a paged txn.Store over a storetest store, with the keys its base
// state holds and the pairs that carry a relationship.
type bufStore struct {
	s     *storetest.Store[string, int64]
	ts    *stxn.Store[string, int64]
	keys  []string
	edges [][2]string
	next  int // the next fresh key's number
}

// newBufStore opens a txn.Store with op cap maxOps over s and commits a random
// base state through it.
func newBufStore(ctx context.Context, t *testing.T, r *rand.Rand, s *storetest.Store[string, int64], maxOps int) *bufStore {
	t.Helper()
	ts, err := pagedcommit.NewStore(s.Opened().Graph(),
		stxn.Options[string, int64]{Codec: stxn.NewStringCodec(), WeightCodec: stxn.NewInt64WeightCodec()}, maxOps)
	if err != nil {
		t.Fatalf("pagedcommit.NewStore: %v", err)
	}
	b := &bufStore{s: s, ts: ts}
	base := stxn.MaxTxnOpsUnlimited
	bs, err := pagedcommit.NewStore(s.Opened().Graph(),
		stxn.Options[string, int64]{Codec: stxn.NewStringCodec(), WeightCodec: stxn.NewInt64WeightCodec()}, base)
	if err != nil {
		t.Fatalf("pagedcommit.NewStore: %v", err)
	}
	tx, err := bs.BeginCtx(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for range testfw.IntBetween(r, 4, 12) {
		k := b.fresh()
		b.keys = append(b.keys, k)
		mustStage(t, tx.AddNode(k))
		mustStage(t, tx.SetNodeProperty(k, "p", value.Int64Value(r.Int64N(1000))))
	}
	for range testfw.IntBetween(r, 2, 8) {
		a, c := testfw.Pick(r, b.keys), testfw.Pick(r, b.keys)
		mustStage(t, tx.AddEdge(a, c, r.Int64N(100)))
		b.edges = append(b.edges, [2]string{a, c})
	}
	if err := tx.CommitCtx(ctx); err != nil {
		t.Fatalf("commit the base state: %v", err)
	}
	return b
}

func (b *bufStore) fresh() string {
	b.next++
	return fmt.Sprintf("k%d", b.next)
}

func mustStage(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("stage an op: %v", err)
	}
}

// stageValid stages one random op the backend accepts.
func (b *bufStore) stageValid(t *testing.T, r *rand.Rand, tx *stxn.Tx[string, int64], created *[]string) {
	t.Helper()
	pool := append(append([]string(nil), b.keys...), *created...)
	switch r.IntN(5) {
	case 0:
		k := b.fresh()
		*created = append(*created, k)
		mustStage(t, tx.AddNode(k))
	case 1:
		mustStage(t, tx.SetNodeProperty(testfw.Pick(r, pool), fmt.Sprintf("q%d", r.IntN(3)),
			randgen.PropertyValue(r, []value.PropertyKind{value.PropInt64, value.PropString, value.PropFloat64}, 32)))
	case 2:
		mustStage(t, tx.SetNodeLabel(testfw.Pick(r, pool), fmt.Sprintf("L%d", r.IntN(3))))
	case 3:
		mustStage(t, tx.AddEdge(testfw.Pick(r, pool), testfw.Pick(r, pool), r.Int64N(100)))
	default:
		mustStage(t, tx.DelNodeProperty(testfw.Pick(r, pool), "p"))
	}
}

// failingOp is an op the paged backend refuses at commit, and the class of
// its error.
type failingOp struct {
	name  string
	stage func(t *testing.T, r *rand.Rand, b *bufStore, tx *stxn.Tx[string, int64])
	want  error
}

func failingOps() []failingOp {
	return []failingOp{
		{name: "nested list property", want: stxn.ErrNestedPropertyList,
			stage: func(t *testing.T, r *rand.Rand, b *bufStore, tx *stxn.Tx[string, int64]) {
				inner := value.ListValue([]value.PropertyValue{value.Int64Value(r.Int64())})
				// PreValidated: the buffer-time validator would refuse the
				// value before the backend sees it.
				mustStage(t, tx.SetNodePropertyPreValidated(testfw.Pick(r, b.keys), "bad", value.ListValue([]value.PropertyValue{inner})))
			}},
		{name: "relationship metadata without adjacency", want: stxn.ErrNotSupportedByPagedStore,
			stage: func(t *testing.T, r *rand.Rand, b *bufStore, tx *stxn.Tx[string, int64]) {
				e := testfw.Pick(r, b.edges)
				mustStage(t, tx.RemoveEdgeInstanceByHandle(e[0], e[1], 1))
			}},
		{name: "delete a node with relationships", want: paged.ErrNodeHasRelationships,
			stage: func(t *testing.T, r *rand.Rand, b *bufStore, tx *stxn.Tx[string, int64]) {
				mustStage(t, tx.RemoveNode(testfw.Pick(r, b.edges)[0]))
			}},
	}
}

// TestOpBufferAtomic: a buffer whose k-th op the backend refuses (k drawn,
// valid ops before and after it) commits nothing: the store's state is
// unchanged and the error carries the refusal's class. The store stays usable:
// a valid buffer commits after each refusal.
func TestOpBufferAtomic(t *testing.T) {
	testfw.Begin(t)
	testfw.Iterate(t, func(t *testing.T, env *testfw.Env) {
		ctx := ctxFor(t)
		r := env.Rand()
		s := storetest.Open[string, int64](t, env)
		b := newBufStore(ctx, t, r, s, 0)
		fails := failingOps()
		for round := range testfw.AtLeast(r, 6) {
			f := testfw.Pick(r, fails)
			before := fingerprint(ctx, t, s.Graph())
			tx, err := b.ts.BeginCtx(ctx)
			if err != nil {
				t.Fatal(err)
			}
			n := testfw.IntBetween(r, 0, 12)
			k := r.IntN(n + 1)
			var created []string
			for i := range n + 1 {
				if i == k {
					f.stage(t, r, b, tx)
					continue
				}
				b.stageValid(t, r, tx, &created)
			}
			err = tx.CommitCtx(ctx)
			if !errors.Is(err, f.want) {
				t.Fatalf("round %d (%s at op %d of %d): Commit = %v, want an error wrapping %v", round, f.name, k, n+1, err, f.want)
			}
			if after := fingerprint(ctx, t, s.Graph()); after != before {
				t.Fatalf("round %d (%s at op %d of %d): a refused commit changed the store:\nbefore:\n%s\nafter:\n%s", round, f.name, k, n+1, before, after)
			}
			tx, err = b.ts.BeginCtx(ctx)
			if err != nil {
				t.Fatal(err)
			}
			created = created[:0]
			for range testfw.IntBetween(r, 1, 6) {
				b.stageValid(t, r, tx, &created)
			}
			if err := tx.CommitCtx(ctx); err != nil {
				t.Fatalf("round %d: a valid buffer after the refusal: %v", round, err)
			}
			b.keys = append(b.keys, created...)
		}
		closeStore(ctx, t, s)
	})
}

// TestOpBufferCap: a buffer of cap+1 ops is refused at commit with
// txn.ErrTransactionTooLarge and changes nothing; a buffer of cap ops commits.
func TestOpBufferCap(t *testing.T) {
	env := testfw.Begin(t)
	ctx := ctxFor(t)
	r := env.Rand()
	s := storetest.Open[string, int64](t, env)
	limit := testfw.IntBetween(r, 1, 12)
	b := newBufStore(ctx, t, r, s, limit)
	if got := b.ts.MaxTxnOps(); got != limit {
		t.Fatalf("MaxTxnOps() = %d, want %d", got, limit)
	}
	for round := range testfw.AtLeast(r, 3) {
		before := fingerprint(ctx, t, s.Graph())
		tx, err := b.ts.BeginCtx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		over := make([]string, limit+1)
		for i := range over {
			over[i] = b.fresh()
			mustStage(t, tx.AddNode(over[i]))
		}
		if err := tx.CommitCtx(ctx); !errors.Is(err, stxn.ErrTransactionTooLarge) {
			t.Fatalf("round %d: Commit of %d ops with cap %d = %v, want ErrTransactionTooLarge", round, limit+1, limit, err)
		}
		if after := fingerprint(ctx, t, s.Graph()); after != before {
			t.Fatalf("round %d: a refused oversized commit changed the store", round)
		}
		tx, err = b.ts.BeginCtx(ctx)
		if err != nil {
			t.Fatal(err)
		}
		in := make([]string, limit)
		for i := range in {
			in[i] = b.fresh()
			mustStage(t, tx.AddNode(in[i]))
		}
		if err := tx.CommitCtx(ctx); err != nil {
			t.Fatalf("round %d: Commit of %d ops with cap %d: %v", round, limit, limit, err)
		}
		for _, k := range in {
			if _, ok := nodeID(ctx, t, s.Graph(), k); !ok {
				t.Fatalf("round %d: node %q of a committed buffer is missing", round, k)
			}
		}
		for _, k := range over {
			if _, ok := nodeID(ctx, t, s.Graph(), k); ok {
				t.Fatalf("round %d: node %q of the refused buffer is present", round, k)
			}
		}
	}
	closeStore(ctx, t, s)
}
