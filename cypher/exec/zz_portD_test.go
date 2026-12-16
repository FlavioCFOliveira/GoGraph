package exec_test

import (
	"context"
	"errors"
	"fmt"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// portDOpen opens, creating it when absent, the [string, float64] paged store
// in dir, recovering what a previous process committed there.
func portDOpen(dir string) (*store.Opened[string, float64], error) {
	o, err := store.OpenCtx(context.Background(), dir, store.Options[string, float64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
	})
	if err != nil {
		return nil, fmt.Errorf("store.OpenCtx(%s): %w", dir, err)
	}
	return o, nil
}

// portDClose closes the engine over o and then o itself.
func portDClose(eng *cypher.Engine, o *store.Opened[string, float64]) error {
	return errors.Join(eng.Close(), o.Close())
}

// portDCount runs query (a write when write is set) to completion and returns
// the number of rows it produced. Closing the result commits a write.
func portDCount(eng *cypher.Engine, query string, write bool) (int, error) {
	ctx := context.Background()
	var (
		res *cypher.Result
		err error
	)
	if write {
		res, err = eng.RunInTx(ctx, query, nil)
	} else {
		res, err = eng.Run(ctx, query, nil)
	}
	if err != nil {
		return 0, fmt.Errorf("%s: %w", query, err)
	}
	n := 0
	for res.Next() {
		n++
	}
	if err := errors.Join(res.Err(), res.Close()); err != nil {
		return 0, fmt.Errorf("%s: %w", query, err)
	}
	return n, nil
}
