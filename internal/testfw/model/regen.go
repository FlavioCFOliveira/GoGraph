package model

import (
	"context"
	"fmt"
	"math"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/kernel"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// The property keys of a regenerated store: every node holds its node index
// under RegenIndexKey and its regenerated value under RegenValueKey, both
// int64.
const (
	RegenIndexKey = "ri"
	RegenValueKey = "rp"
)

// regenMaxPeriod bounds the write period of a node: node i is rewritten every
// Period(i) versions, Period(i) in [1, regenMaxPeriod].
const regenMaxPeriod = 8

// regenBatch is the number of nodes one transaction of ApplyRegen writes.
const regenBatch = 4096

// Regen is a seed-regenerated expectation, the analogue of the Apache Lucene
// test framework's RandomPostingsTester: the value of node i at version v is a
// pure function of the seed, i and v, so a test verifies a store of any size
// holding no per-node model.
//
// Node i (0 ≤ i < n) is created at version 1 and rewritten at every version
// v ≥ 2 that is a multiple of Period(i); its value at version v is a hash of
// the seed, i and the last version at or before v that wrote it.
//
// A Regen is an immutable value, safe for concurrent use.
type Regen struct {
	seed uint64
}

// NewRegen returns the expectation of seed; draw seed from testfw.Env.Rand.
func NewRegen(seed uint64) Regen { return Regen{seed: seed} }

// mix64 is the fmix64 finaliser of MurmurHash3: a bijective avalanche of x.
func mix64(x uint64) uint64 {
	x ^= x >> 33
	x *= 0xff51afd7ed558ccd
	x ^= x >> 33
	x *= 0xc4ceb9fe1a85ec53
	x ^= x >> 33
	return x
}

// Period returns the write period of node i, in [1, 8].
func (r Regen) Period(i uint64) uint64 {
	return 1 + mix64(r.seed^mix64(i^0x9E3779B97F4A7C15))%regenMaxPeriod
}

// Written reports whether version v writes node i: version 1 creates every
// node; a later version rewrites node i when it is a multiple of Period(i).
func (r Regen) Written(i, v uint64) bool {
	return v == 1 || (v > 1 && v%r.Period(i) == 0)
}

// LastWrite returns the last version at or before v that wrote node i; v
// must be at least 1.
func (r Regen) LastWrite(i, v uint64) uint64 {
	if v < 1 {
		panic("model: Regen.LastWrite: version 0 holds no node")
	}
	if w := v - v%r.Period(i); w >= 1 {
		return w
	}
	return 1
}

// Value returns the value of node i at version v (v ≥ 1).
func (r Regen) Value(i, v uint64) int64 {
	return int64(mix64(r.seed ^ mix64(i) ^ mix64(r.LastWrite(i, v)<<1|1))) //nolint:gosec // G115: a deliberate bit reinterpretation of the hash; every int64 is a valid value
}

// ApplyRegen writes version v of the n-node store of r to g, which must hold
// version v−1 (nothing for v = 1) and have no other writer: version 1 creates
// the n nodes, a later version sets RegenValueKey on every node it writes.
// It runs bounded transactions of 4096 nodes, streaming the nodes of a read
// snapshot for v ≥ 2, so it holds O(1) memory.
func ApplyRegen[N comparable, W any](ctx context.Context, g *paged.Graph[N, W], r Regen, n, v uint64) error {
	if v == 0 {
		return fmt.Errorf("model: ApplyRegen: version 0 writes nothing")
	}
	if n > math.MaxInt64 {
		return fmt.Errorf("model: ApplyRegen: %d nodes exceed the int64 node index", n)
	}
	if v == 1 {
		for lo := uint64(0); lo < n; lo += regenBatch {
			hi := min(lo+regenBatch, n)
			if err := g.Update(ctx, func(tx *paged.Tx[N, W]) error {
				props := make([]paged.Property, 2)
				for i := lo; i < hi; i++ {
					props[0] = paged.Property{Key: RegenIndexKey, Value: value.Int64Value(int64(i))} //nolint:gosec // G115: i < n <= math.MaxInt64, checked above
					props[1] = paged.Property{Key: RegenValueKey, Value: value.Int64Value(r.Value(i, 1))}
					if _, err := tx.CreateNode(ctx, nil, props); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return fmt.Errorf("model: ApplyRegen: create nodes [%d, %d): %w", lo, hi, err)
			}
		}
		return nil
	}
	snap := g.BeginRead()
	defer g.EndRead(snap)
	type write struct{ id, i uint64 }
	batch := make([]write, 0, regenBatch)
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		err := g.Update(ctx, func(tx *paged.Tx[N, W]) error {
			for _, w := range batch {
				if err := tx.SetNodeProperty(ctx, w.id, RegenValueKey, value.Int64Value(r.Value(w.i, v))); err != nil {
					return err
				}
			}
			return nil
		})
		batch = batch[:0]
		return err
	}
	err := scanRegen(ctx, g, snap, func(id, i uint64, _ int64) error {
		if !r.Written(i, v) {
			return nil
		}
		batch = append(batch, write{id, i})
		if len(batch) == regenBatch {
			return flush()
		}
		return nil
	})
	if err == nil {
		err = flush()
	}
	if err != nil {
		return fmt.Errorf("model: ApplyRegen version %d: %w", v, err)
	}
	return nil
}

// VerifyRegen checks that g at snap holds exactly version v of the n-node
// store of r: n nodes, each holding a distinct node index i < n and the value
// r.Value(i, v). It streams a node scan and keeps one bit per node, so its
// memory is n/8 bytes. The error names the first offending node.
func VerifyRegen[N comparable, W any](ctx context.Context, g *paged.Graph[N, W], snap *paged.Snapshot, r Regen, n, v uint64) error {
	seen := make([]uint64, (n+63)/64)
	var count uint64
	err := scanRegen(ctx, g, snap, func(id, i uint64, got int64) error {
		if i >= n {
			return fmt.Errorf("node %d holds index %d, outside [0, %d)", id, i, n)
		}
		if seen[i/64]&(1<<(i%64)) != 0 {
			return fmt.Errorf("node %d holds index %d, which another node holds", id, i)
		}
		seen[i/64] |= 1 << (i % 64)
		count++
		if want := r.Value(i, v); got != want {
			return fmt.Errorf("node %d (index %d): %s = %d, want %d (version %d, last written at %d)",
				id, i, RegenValueKey, got, want, v, r.LastWrite(i, v))
		}
		return nil
	})
	if err == nil && count != n {
		err = fmt.Errorf("%d nodes, want %d", count, n)
	}
	if err != nil {
		return fmt.Errorf("model: VerifyRegen version %d: %w", v, err)
	}
	return nil
}

// scanRegen calls fn with the id, node index and value of every node of g at
// snap, in id order.
func scanRegen[N comparable, W any](ctx context.Context, g *paged.Graph[N, W], snap *paged.Snapshot, fn func(id, i uint64, val int64) error) error {
	rv, ok := g.PagedView(snap).(*paged.ReadView[N, W])
	if !ok || rv == nil {
		return fmt.Errorf("snapshot has no paged read view")
	}
	s := rv.Snapshot()
	ikey, iok, err := g.Tokens().Lookup(ctx, record.TokenPropKey, RegenIndexKey)
	if err != nil {
		return err
	}
	vkey, vok, err := g.Tokens().Lookup(ctx, record.TokenPropKey, RegenValueKey)
	if err != nil {
		return err
	}
	k := g.Kernel()
	nc := k.NodeCursor()
	defer nc.Close()
	pc := k.PropertyCursor()
	defer pc.Close()
	nc.Scan(ctx, s, 0, 0)
	for nc.Next() {
		id := nc.ID()
		if !iok || !vok {
			return fmt.Errorf("node %d: the store has no %q or %q property key", id, RegenIndexKey, RegenValueKey)
		}
		if err := nc.Properties(pc); err != nil {
			return fmt.Errorf("node %d: %w", id, err)
		}
		i, err := regenInt(pc, ikey)
		if err != nil {
			return fmt.Errorf("node %d %s: %w", id, RegenIndexKey, err)
		}
		val, err := regenInt(pc, vkey)
		if err != nil {
			return fmt.Errorf("node %d %s: %w", id, RegenValueKey, err)
		}
		if i < 0 {
			return fmt.Errorf("node %d holds negative index %d", id, i)
		}
		if err := fn(id, uint64(i), val); err != nil {
			return err
		}
	}
	if err := nc.Err(); err != nil {
		return fmt.Errorf("node scan: %w", err)
	}
	return nil
}

// regenInt reads the inline int64 of property key from pc.
func regenInt(pc *kernel.PropertyCursor, key uint32) (int64, error) {
	ok, err := pc.Find(key)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, fmt.Errorf("missing")
	}
	x, ok := pc.Int64()
	if !ok {
		return 0, fmt.Errorf("not an inline int64 (kind %d)", pc.Kind())
	}
	return x, nil
}
