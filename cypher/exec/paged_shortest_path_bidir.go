package exec

// paged_shortest_path_bidir.go — the two-sided search of shortestPath() for one pair of nodes
// (rmp #4019).
//
// # The search
//
// One BFS grows from the source, one from the target against the direction of the pattern,
// a whole level at a time, the smaller frontier first. They meet after about half the
// levels each, so a pair at distance d expands two balls of radius d/2 instead of one of radius d.
//
// # The path is the one of the one-sided search
//
// [pagedPathSearch.bfsPair] sets the predecessor of a node to its first discoverer, and a
// frontier is in the order of discovery. By induction on the levels, that order is the
// lexicographic order of the paths written as the positions of their arcs at each node, so
// bfsPair returns the least of the shortest paths in that order. The two-sided search
// returns the same one:
//
//   - every shortest path crosses the last level lf of the source side at a node whose distance
//     to the target is lb = d - lf. The least path crosses the first of these nodes in the order of
//     discovery, and its first part is the predecessor chain of that node;
//   - its second part takes, at each node, the first arc to a node one step nearer
//     to the target. The target side knows the distance of all of them, because its levels up to lb
//     are whole.
//
// So a row gets the same path whichever search answers it, and the operator may take the one that
// costs less.
//
// Conditions on single elements restrict the graph of both sides alike. An element whose condition
// raises an error matters when a search tests it: if the two-sided search meets one, the operator
// takes the one-sided search and its rules for errors; if it finds the path without testing
// one, that path stands.
//
// # Bounded work
//
// The source side reads no relationship that bfsPair does not read. The target side can have far
// more to read than the whole one-sided search: a target with a million incoming relationships two
// steps from the source, or one that a long chain leads to and the source does not reach. So all that
// the target side reads, over the whole search and with the levels it gives up, stays within
// bidirMinReads and bidirShare times what the source side has read. A level that does not fit
// is taken back, and tried again when the source side has read twice as much; meanwhile the source side goes on.

import (
	"errors"

	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
)

// The target side may read bidirMinReads relationships, and bidirShare more for each one that the
// source side has read.
const (
	bidirMinReads = 64
	bidirShare    = 4
)

// errPathEndsDisagree reports a relationship that one of its nodes shows and the other does not.
var errPathEndsDisagree = errors.New("exec: a relationship of a shortest path is missing at one of its nodes")

// pagedBackSide is the target side of the two-sided search: the distance to the target of each
// node found, and the last whole level. The structures are reused and charged at their
// high-water marks.
type pagedBackSide struct {
	dist      map[uint64]int
	frontier  []uint64
	next      []uint64
	distN     chargedLen
	frontierN chargedLen
	nextN     chargedLen
}

// backDistBytes is the key and value size of a pagedBackSide.dist entry.
const backDistBytes = 16

// pair answers the row (src, dst), src != dst, without a predicate. The first row of a source
// takes the two-sided search; when the next one has the same source, one tree
// serves the rest of the run ([pagedSourceTree]). Both return the same path.
func (s *pagedPathSearch) pair(src, dst uint64) (expr.Value, bool, error) {
	again := s.haveLast && s.lastSrc == src || s.tree.valid && s.tree.src == src
	s.haveLast, s.lastSrc = true, src
	if again {
		return s.treePair(src, dst)
	}
	return s.twoSided(src, dst, false)
}

// admittedPair answers a row whose conditions are all on single elements (s.elem); the caller has
// admitted src and dst. An error of a condition is left in s.elem.err only when the one-sided search
// meets one: the target side may test an element that search never comes to.
func (s *pagedPathSearch) admittedPair(src, dst uint64) (expr.Value, bool, error) {
	path, found, err := s.twoSided(src, dst, true)
	if err == nil && s.elem.err != nil {
		s.elem.err = nil
		return s.bfsPair(src, dst, true)
	}
	return path, found, err
}

// twoSided is the two-sided search from src to dst (src != dst). With admit set, only the arcs and
// nodes the element predicates admit are crossed; the caller has admitted src and dst.
func (s *pagedPathSearch) twoSided(src, dst uint64, admit bool) (expr.Value, bool, error) {
	if err := s.twoSidedSeed(src, dst); err != nil {
		return nil, false, err
	}
	b := &s.back
	var (
		lf, lb     int   // the levels of the two sides that are whole
		read       int64 // the relationships the source side has read
		backRead   int64 // those the target side has read, given-up levels included
		retryAfter int64 // the target side waits until read has reached it
	)
	for len(s.frontier) > 0 && len(b.frontier) > 0 {
		if err := s.t.ctx.Err(); err != nil {
			return nil, false, err
		}
		if s.beyond(lf + lb + 1) {
			break
		}
		if left := bidirMinReads + bidirShare*read - backRead; len(s.frontier) > len(b.frontier) && read >= retryAfter && left > 0 {
			before := s.t.reads
			whole, met, err := s.expandBack(lb+1, left, admit)
			if err != nil {
				return nil, false, err
			}
			backRead += s.t.reads - before
			if !whole {
				retryAfter = 2*read + bidirMinReads
				continue
			}
			lb++
			if !met {
				continue
			}
			for _, u := range s.frontier {
				if _, ok := b.dist[u]; ok {
					return s.twoSidedPath(src, u, lf, lb, admit)
				}
			}
			return nil, false, errPathEndsDisagree // met is a node of the source frontier
		}
		before := s.t.reads
		s.next = s.next[:0]
		for _, u := range s.frontier {
			meet, found, err := s.expandTo(u, admit)
			if err != nil {
				return nil, false, err
			}
			if found {
				return s.twoSidedPath(src, meet, lf+1, lb, admit)
			}
		}
		read += s.t.reads - before
		s.swapLevels()
		lf++
	}
	return expr.Null, false, nil
}

// twoSidedSeed starts both sides.
func (s *pagedPathSearch) twoSidedSeed(src, dst uint64) error {
	if s.pred == nil {
		s.pred = make(map[uint64]pagedPred)
	}
	clear(s.pred)
	if err := s.t.charge(&s.predN, 1, pagedMapEntryBytes(pagedPredBytes)); err != nil {
		return err
	}
	s.pred[src] = pagedPred{parent: src}
	if err := s.seed(src); err != nil {
		return err
	}
	b := &s.back
	if b.dist == nil {
		b.dist = make(map[uint64]int)
	}
	clear(b.dist)
	if err := s.t.charge(&b.distN, 1, pagedMapEntryBytes(backDistBytes)); err != nil {
		return err
	}
	b.dist[dst] = 0
	if err := s.t.charge(&b.frontierN, 1, pagedU64Bytes); err != nil {
		return err
	}
	b.frontier = append(b.frontier[:0], dst)
	return nil
}

// expandTo expands u, a node of the source frontier, and stops at the first node that the target
// side has: the two sides had not met before this level, so that node is on its last level.
func (s *pagedPathSearch) expandTo(u uint64, admit bool) (meet uint64, found bool, err error) {
	s.t.start(u, s.dir)
	for {
		arc, ok := s.t.next()
		if !ok {
			break
		}
		if _, seen := s.pred[arc.nbr]; seen {
			continue
		}
		if admit {
			if ok, err := s.admitArc(u, arc); err != nil {
				return 0, false, err
			} else if !ok {
				continue
			}
		}
		if err := s.t.charge(&s.predN, len(s.pred)+1, pagedMapEntryBytes(pagedPredBytes)); err != nil {
			return 0, false, err
		}
		s.pred[arc.nbr] = pagedPred{parent: u, rel: arc.rel, in: arc.in}
		if _, ok := s.back.dist[arc.nbr]; ok {
			return arc.nbr, true, nil
		}
		if err := s.pushNext(arc.nbr); err != nil {
			return 0, false, err
		}
	}
	return 0, false, s.t.err()
}

// expandBack expands the target frontier to level, reading at most limit relationships. whole is
// false when that was not enough, and the level is then taken back. met reports that a node of the
// new level is a node of the source side, which is then on its last level.
func (s *pagedPathSearch) expandBack(level int, limit int64, admit bool) (whole, met bool, err error) {
	b := &s.back
	b.next = b.next[:0]
	last := s.t.reads + limit
	for _, u := range b.frontier {
		s.t.start(u, s.revDir)
		for {
			arc, ok := s.t.next()
			if !ok {
				break
			}
			if s.t.reads > last {
				for _, v := range b.next {
					delete(b.dist, v)
				}
				return false, false, nil
			}
			if _, seen := b.dist[arc.nbr]; seen {
				continue
			}
			if admit {
				if ok, err := s.admitArc(u, arc); err != nil {
					return false, false, err
				} else if !ok {
					continue
				}
			}
			if err := s.t.charge(&b.distN, len(b.dist)+1, pagedMapEntryBytes(backDistBytes)); err != nil {
				return false, false, err
			}
			b.dist[arc.nbr] = level
			if err := s.t.charge(&b.nextN, len(b.next)+1, pagedU64Bytes); err != nil {
				return false, false, err
			}
			b.next = append(b.next, arc.nbr)
			if _, ok := s.pred[arc.nbr]; ok {
				met = true
			}
		}
		if err := s.t.err(); err != nil {
			return false, false, err
		}
	}
	b.frontier, b.next = b.next, b.frontier
	b.frontierN, b.nextN = b.nextN, b.frontierN
	return true, met, nil
}

// twoSidedPath builds the path src → … → meet, lf hops from the source side, followed by the lb hops
// to the target, each the first arc that leads one step nearer.
func (s *pagedPathSearch) twoSidedPath(src, meet uint64, lf, lb int, admit bool) (expr.Value, bool, error) {
	if lf+lb < s.minHops {
		return expr.Null, false, nil
	}
	lv := make(expr.ListValue, 1+VLEHopStride*(lf+lb))
	lv[0] = expr.IntegerValue(int64(src))
	for cur, i := meet, lf-1; cur != src; i-- {
		p := s.pred[cur]
		writeHop(lv, i, hop{dstID: cur, fwdPos: p.rel, reversed: p.in})
		cur = p.parent
	}
	for cur, left := meet, lb; left > 0; left-- {
		arc, ok, err := s.nearer(cur, left-1, admit)
		if err != nil {
			return nil, false, err
		}
		if !ok {
			return expr.Null, false, s.lostPath(admit)
		}
		writeHop(lv, lf+lb-left, arc.hop())
		cur = arc.nbr
	}
	return lv, true, nil
}

// lostPath is the error of a path whose next arc is not found: none when a condition has raised an
// error since, which the caller finds in the filter and searches again.
func (s *pagedPathSearch) lostPath(admit bool) error {
	if !admit || s.elem.err == nil {
		return errPathEndsDisagree
	}
	return nil
}

// nearer returns the first arc of u to a node at distance left from the target.
func (s *pagedPathSearch) nearer(u uint64, left int, admit bool) (pagedArc, bool, error) {
	s.t.start(u, s.dir)
	for {
		arc, ok := s.t.next()
		if !ok {
			return pagedArc{}, false, s.t.err()
		}
		if d, ok := s.back.dist[arc.nbr]; !ok || d != left {
			continue
		}
		if admit {
			if ok, err := s.admitArc(u, arc); err != nil {
				return pagedArc{}, false, err
			} else if !ok {
				continue
			}
		}
		return arc, true, nil
	}
}
