package paged_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestFailedCreateIsNotCommitted_4156: the first transaction of a CREATE commits, and its definition
// cannot be put in force, or its index not be built. The definition is dropped then, so the error must
// not say that the transaction is committed. Nor when the store has failed and the drop too: the next
// open drops the definition (TestFailedCreateIndexDroppedAtOpen).
func TestFailedCreateIsNotCommitted_4156(t *testing.T) {
	const rootDirectory = 3 // the page of index.bin that the opening of every tree reads
	for name, create := range map[string]func(context.Context, *paged.Graph[int, int64]) error{
		"constraint": func(ctx context.Context, g *paged.Graph[int, int64]) error {
			_, err := g.CreateConstraint(ctx, paged.ConstraintSpec{Name: "x", Token: "R", PropKey: "p", Entity: record.SchemaNodes, Kind: index.ConstraintUnique})
			return err
		},
		"index": func(ctx context.Context, g *paged.Graph[int, int64]) error {
			_, err := g.CreateIndex(ctx, paged.IndexSpec{Name: "x", Token: "R", PropKey: "p", Entity: record.SchemaNodes, Kind: 2})
			return err
		},
	} {
		for _, storeFails := range []bool{false, true} {
			t.Run(name+map[bool]string{false: ", context ends", true: ", store fails"}[storeFails], func(t *testing.T) {
				testfw.Begin(t)
				var fire atomic.Pointer[func()]
				g, err := paged.OpenInMemory(t.Context(), intConfig(), &paged.Options{CommitHooks: &commithold.Hooks{AfterPublish: func(uint64, uint64) {
					if f := fire.Swap(nil); f != nil {
						(*f)()
					}
				}}})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = g.Close(context.Background()) }() // it reports the failure of the store again
				for kind, token := range map[record.TokenKind]string{record.TokenLabel: "R", record.TokenPropKey: "p"} {
					if _, err := g.Tokens().Create(t.Context(), kind, token); err != nil {
						t.Fatal(err)
					}
				}
				pager := g.Components().Pager
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				hold := func() { // the directory is latched while the tree is opened, and free for the drop
					f, err := pager.LatchExclusive(context.Background(), pagefile.FileKindIndex, rootDirectory)
					if err != nil {
						t.Error(err)
						return
					}
					cancel()
					if storeFails {
						_ = pager.Fail(errors.New("injected failure")) // CREATE returns it
					}
					time.AfterFunc(50*time.Millisecond, func() { g.Components().Frames.ExclusiveRelease(f) })
				}
				fire.Store(&hold)
				err = create(ctx, g)
				t.Log(err)
				if err == nil || fire.Load() != nil {
					t.Fatalf("setup: %v, and the hook ran: %v", err, fire.Load() == nil)
				}
				if errors.Is(err, paged.ErrCommitted) {
					t.Errorf("it says that it is committed: %v", err)
				}
				if storeFails {
					if !errors.Is(err, pagefile.ErrStoreUnavailable) {
						t.Errorf("%v, want ErrStoreUnavailable", err)
					}
					return
				}
				if errors.Is(err, paged.ErrCommitUnknown) || !errors.Is(err, context.Canceled) {
					t.Errorf("%v, want context.Canceled alone", err)
				}
				if state, ok := schemaState(t.Context(), t, g.Components(), "x"); ok {
					t.Errorf("the definition is still there, in state %v", state)
				}
				if err := create(t.Context(), g); err != nil {
					t.Errorf("the same statement again: %v", err)
				}
			})
		}
	}
}
