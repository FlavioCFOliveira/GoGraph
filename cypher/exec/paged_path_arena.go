package exec

import (
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// paged_path_arena.go — reuse of the work arrays of allShortestPaths (rmp #4237).
//
// The search keeps a predecessor list for every node it reaches. Each statement grew the arrays
// of these lists from nothing, copied them at each growth and dropped them at its end: 63 % of
// the bytes that a mixed load allocated. [PagedAllShortestPaths] now takes them from a
// [sync.Pool] and gives them back when it is closed. They hold ids and indexes, never a value or
// a pointer, and the paths of a result are copied out of them.

// The bounds of what the pool keeps, in elements: 2 MiB of links, 256 KiB for each level of the
// search. The map is small, because each search clears it whole, however few nodes it reaches.
const (
	maxPooledLinks  = 2 << 20 / pagedPredLinkBytes
	maxPooledLevel  = 256 << 10 / pagedU64Bytes
	maxPooledLevels = 4 << 10
	// pooledShare is the part of the memory limit of a statement, one in pooledShare, that
	// pooled arrays may take: the search may need less than they hold.
	pooledShare = 16
)

// pathArena is the pooled form of the arrays of a [pagedPathSearch].
type pathArena struct {
	links          []pagedPredLink
	levels         map[uint64]pagedLevelNode
	levelsN        chargedLen // what levels has held
	frontier, next []uint64
}

// bytes is what a holds, as the search charges it.
func (a *pathArena) bytes() int64 {
	return int64(cap(a.links))*pagedPredLinkBytes + int64(a.levelsN)*pagedMapEntryBytes(pagedLevelNodeBytes) +
		int64(cap(a.frontier)+cap(a.next))*pagedU64Bytes
}

var pathArenaPool sync.Pool // of *pathArena

// takeArena gives the search the arrays of an earlier one, charged to its account, unless it has
// its own already. The search goes on without them when the account has no room.
func (s *pagedPathSearch) takeArena() {
	if s.arena != nil {
		return
	}
	metrics.IncCounter("cypher.pool.path_arena.get", 1)
	a, _ := pathArenaPool.Get().(*pathArena)
	if a == nil {
		metrics.IncCounter("cypher.pool.path_arena.new", 1)
		a = new(pathArena)
	}
	s.arena = a
	n, limit := a.bytes(), s.t.mem.StatementLimit()
	if (limit > 0 && n > limit/pooledShare) || !s.t.mem.TryGrow(n) {
		*a = pathArena{}
		return
	}
	s.links, s.linksN = a.links[:0], chargedLen(cap(a.links))
	s.levels, s.levelsN = a.levels, a.levelsN
	s.frontier, s.frontierN = a.frontier[:0], chargedLen(cap(a.frontier))
	s.next, s.nextN = a.next[:0], chargedLen(cap(a.next))
}

// putArena gives the arrays back, those that are not too large, and leaves the search without.
func (s *pagedPathSearch) putArena() {
	a := s.arena
	if a == nil {
		return
	}
	s.arena = nil
	*a = pathArena{}
	if cap(s.links) <= maxPooledLinks {
		a.links = s.links[:0]
	}
	if s.levelsN <= maxPooledLevels {
		clear(s.levels)
		a.levels, a.levelsN = s.levels, s.levelsN
	}
	if cap(s.frontier) <= maxPooledLevel {
		a.frontier = s.frontier[:0]
	}
	if cap(s.next) <= maxPooledLevel {
		a.next = s.next[:0]
	}
	s.links, s.levels, s.frontier, s.next = nil, nil, nil, nil
	metrics.IncCounter("cypher.pool.path_arena.put", 1)
	pathArenaPool.Put(a)
}
