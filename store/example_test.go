package store_test

import (
	"context"
	"fmt"
	"os"

	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// ExampleOpen creates a paged store, commits one edge per open, closes it,
// and reopens it with store.Open: every committed edge is read back from the
// store.
func ExampleOpen() {
	dir, err := os.MkdirTemp("", "store-open-example")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	opts := store.Options[string, float64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
	}
	for _, e := range [][2]string{{"alice", "bob"}, {"bob", "carol"}} {
		o, err := store.Open(dir, opts)
		if err != nil {
			panic(err)
		}
		tx := o.Store().Begin()
		if err := tx.AddEdge(e[0], e[1], 1); err != nil {
			panic(err)
		}
		if err := tx.Commit(); err != nil {
			panic(err)
		}
		if err := o.Close(); err != nil {
			panic(err)
		}
	}

	o, err := store.Open(dir, opts)
	if err != nil {
		panic(err)
	}
	defer func() { _ = o.Close() }()
	ctx := context.Background()
	ab, err := o.Graph().HasEdge(ctx, "alice", "bob")
	if err != nil {
		panic(err)
	}
	bc, err := o.Graph().HasEdge(ctx, "bob", "carol")
	if err != nil {
		panic(err)
	}
	n, err := o.Graph().Order(ctx)
	if err != nil {
		panic(err)
	}
	fmt.Println(ab, bc, n)
	// Output: true true 3
}
