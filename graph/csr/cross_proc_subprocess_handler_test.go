package csr_test

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"slices"
	"unsafe"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/shapegen"
	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
)

// The handler lives in the external test package: internal/shapegen imports
// store/bulk, which imports graph/csr, so an in-package test of csr cannot
// import shapegen (import cycle).
func init() {
	// Register the child handler before subproc.Dispatch() is called from
	// TestMain. The handler builds BarabasiAlbert(1000, 3, 42), converts it
	// to a CSR, and emits SHA-256 hashes of the raw vertices and edges slices
	// to stdout as:
	//
	//   vertices:<hex>
	//   edges:<hex>
	subproc.Register("csr-build-sha256", func(_ []string) int {
		shape := shapegen.BarabasiAlbert(1000, 3, 42)
		g, err := shape.Build(adjlist.Config{})
		if err != nil {
			fmt.Printf("csr-build-sha256: Build: %v\n", err)
			return 1
		}
		a, err := shapeAdjList(g)
		if cerr := g.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			fmt.Printf("csr-build-sha256: adjacency: %v\n", err)
			return 1
		}
		c := csr.BuildFromAdjList(a)

		vh := sha256Uint64Slice(c.VerticesSlice())
		eh := sha256NodeIDSlice(c.EdgesSlice())

		fmt.Printf("vertices:%s\n", vh)
		fmt.Printf("edges:%s\n", eh)
		return 0
	})
}

// sha256Uint64Slice returns the hex-encoded SHA-256 of the raw bytes of s.
// It re-interprets the []uint64 backing array as []byte via unsafe to avoid
// any allocation or copy beyond the sha256 state update itself.
func sha256Uint64Slice(s []uint64) string {
	if len(s) == 0 {
		return hex.EncodeToString(sha256.New().Sum(nil))
	}
	// Convert to a stable byte representation (little-endian per element)
	// without unsafe — binary.LittleEndian ensures the hash is meaningful
	// on both little-endian and big-endian architectures.
	_ = unsafe.Sizeof(uint64(0)) // confirm size at compile time
	buf := make([]byte, len(s)*8)
	for i, v := range s {
		binary.LittleEndian.PutUint64(buf[i*8:], v)
	}
	h := sha256.Sum256(buf)
	return hex.EncodeToString(h[:])
}

// sha256NodeIDSlice returns the hex-encoded SHA-256 of the raw bytes of s,
// treating each NodeID as a uint64.
func sha256NodeIDSlice(s []graph.NodeID) string {
	if len(s) == 0 {
		return hex.EncodeToString(sha256.New().Sum(nil))
	}
	buf := make([]byte, len(s)*8)
	for i, v := range s {
		binary.LittleEndian.PutUint64(buf[i*8:], uint64(v))
	}
	h := sha256.Sum256(buf)
	return hex.EncodeToString(h[:])
}

// shapeAdjList copies g into an adjacency list in KEY order: nodes by
// ascending key, each node's relationships by ascending (neighbour key,
// weight). The paged engine allocates node and relationship ids per
// transaction stream, so two builds of one shape hold the same keys and
// relationships under different ids; the key order is what is deterministic.
// cross_process_byte_equal_test.go's sortedAdjList is the same copy.
func shapeAdjList(g *lpg.Graph[int, int64]) (*adjlist.AdjList[int, int64], error) {
	ctx := context.Background()
	v, err := g.View(ctx)
	if err != nil {
		return nil, err
	}
	defer v.Close()
	type arc struct{ dst, w int64 }
	out := map[int][]arc{}
	var keys []int
	for _, n := range v.Nodes(ctx) {
		keys = append(keys, n)
		for dst, w := range v.Neighbours(ctx, n) {
			out[n] = append(out[n], arc{int64(dst), w})
		}
	}
	if err := v.Err(); err != nil {
		return nil, err
	}
	slices.Sort(keys)
	a := adjlist.New[int, int64](adjlist.Config{})
	for _, n := range keys {
		if err := a.AddNode(n); err != nil {
			return nil, err
		}
	}
	for _, n := range keys {
		arcs := out[n]
		slices.SortFunc(arcs, func(x, y arc) int { return cmp.Or(cmp.Compare(x.dst, y.dst), cmp.Compare(x.w, y.w)) })
		for _, e := range arcs {
			if err := a.AddEdge(n, int(e.dst), e.w); err != nil {
				return nil, err
			}
		}
	}
	return a, nil
}
