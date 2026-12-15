package store_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// ExampleDB composes a store.DB over a bare WAL writer and a typed store,
// commits a transaction, then closes it with a single DB.Close. The quiesce
// wired with WithQuiesce lets an in-flight commit finish before the WAL is
// flushed and closed; a subsequent append is rejected with
// wal.ErrWriterClosed.
func ExampleDB() {
	dir, err := os.MkdirTemp("", "store-db-example")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	wlog, err := wal.Open(filepath.Join(dir, "wal"))
	if err != nil {
		panic(err)
	}

	g := lpg.New[string, int64](adjlist.Config{})
	st := txn.NewStoreWithCodec(g, wlog, txn.NewStringCodec())

	// Commit one transaction so the stack is live.
	tx := st.Begin()
	if err := tx.AddEdge("alice", "bob", 0); err != nil {
		panic(err)
	}
	if err := tx.Commit(); err != nil {
		panic(err)
	}

	db := store.New(wlog, store.WithQuiesce(st.RunUnderCommitLock))
	if err := db.Close(); err != nil {
		panic(err)
	}

	// The WAL is durably closed: a further append is rejected.
	appendErr := wlog.Append([]byte("after-close"))
	fmt.Println("append after Close is ErrWriterClosed:", errors.Is(appendErr, wal.ErrWriterClosed))

	// Output:
	// append after Close is ErrWriterClosed: true
}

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
