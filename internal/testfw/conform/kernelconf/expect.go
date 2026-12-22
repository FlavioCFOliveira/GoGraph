package kernelconf

import (
	"cmp"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strconv"

	"github.com/FlavioCFOliveira/GoGraph/graph/index/count"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// travEntry is one relationship of a traversal as the kernel reports it.
type travEntry struct {
	typ   uint32
	seg   int // index of the direction segment in the traversal's order
	other uint64
	rel   uint64
	dir   record.Dir
}

func (e travEntry) String() string {
	return fmt.Sprintf("{rel %d type %d dir %d other %d}", e.rel, e.typ, e.dir, e.other)
}

// directions are the traversal directions every node is expanded in.
var directions = []record.Direction{record.Outgoing, record.Incoming, record.Both}

// modelTraversal returns the relationships of node a traversal in direction
// dir over types (nil: every type) must return, in kernel order: type token,
// direction segment (OUT, LOOP for Outgoing; LOOP, IN for Incoming; OUT,
// LOOP, IN for Both), neighbour, relationship id.
func (c *checker) modelTraversal(node uint64, dir record.Direction, types []uint32) []travEntry {
	var out []travEntry
	for _, id := range c.v.RelIDs() {
		rel, _ := c.v.Rel(id)
		tok, ok := c.token(record.TokenRelType, rel.Type)
		if !ok || (types != nil && !slices.Contains(types, tok)) {
			continue
		}
		e := travEntry{typ: tok, rel: id, seg: -1}
		switch {
		case rel.Src == node && rel.Dst == node:
			e.dir, e.other = record.DirLoop, node
			e.seg = map[record.Direction]int{record.Outgoing: 1, record.Incoming: 0, record.Both: 1}[dir]
		case rel.Src == node && dir != record.Incoming:
			e.dir, e.other, e.seg = record.DirOut, rel.Dst, 0
		case rel.Dst == node && dir != record.Outgoing:
			e.dir, e.other = record.DirIn, rel.Src
			e.seg = map[record.Direction]int{record.Incoming: 1, record.Both: 2}[dir]
		}
		if e.seg >= 0 {
			out = append(out, e)
		}
	}
	slices.SortFunc(out, func(a, b travEntry) int {
		return cmp.Or(cmp.Compare(a.typ, b.typ), cmp.Compare(a.seg, b.seg), cmp.Compare(a.other, b.other), cmp.Compare(a.rel, b.rel))
	})
	return out
}

// traversals checks RelTraversalCursor ExpandAll for every node, direction
// and type set, and ExpandInto for every neighbour.
func (c *checker) traversals() {
	tc := c.k.RelTraversalCursor()
	defer tc.Close()
	typeSet := map[uint32]struct{}{}
	for _, id := range c.v.RelIDs() {
		rel, _ := c.v.Rel(id)
		if tok, ok := c.token(record.TokenRelType, rel.Type); ok {
			typeSet[tok] = struct{}{}
		}
	}
	all := make([]uint32, 0, len(typeSet))
	for tok := range typeSet {
		all = append(all, tok)
	}
	slices.Sort(all)
	sets := [][]uint32{nil, {math.MaxUint32 - 7}}
	for _, tok := range all {
		sets = append(sets, []uint32{tok})
	}
	if len(all) > 1 {
		// A random subset, unsorted and with a duplicate: Init copies, sorts
		// and deduplicates it.
		a := all[c.r.IntN(len(all))]
		sub := []uint32{a, all[c.r.IntN(len(all))], a}
		sets = append(sets, sub)
	}
	nodes := append(c.v.NodeIDs(), c.k.NodeIDHighWater()) // plus an absent node
	read := func() []travEntry {
		var got []travEntry
		for tc.Next() {
			got = append(got, travEntry{typ: tc.Type(), other: tc.Other(), rel: tc.RelID(), dir: tc.Dir()})
		}
		if err := tc.Err(); err != nil {
			c.t.Fatalf("kernelconf: RelTraversalCursor: %v", err)
		}
		return got
	}
	for _, n := range nodes {
		for _, dir := range directions {
			for _, types := range sets {
				var filter []uint32
				if types != nil {
					filter = slices.Compact(slices.Sorted(slices.Values(types)))
				}
				want := c.modelTraversal(n, dir, filter)
				tc.Init(c.ctx, c.snap, n, dir, types)
				if got := read(); !travEqual(got, want) {
					c.t.Errorf("kernelconf: RelTraversalCursor.Init(node %d, dir %d, types %v) = %v, want %v (kernel order)", n, dir, types, got, want)
				}
				// ExpandInto: one neighbour the expansion holds, and the node
				// itself (its self-loops).
				nbrs := []uint64{n}
				if len(want) > 0 {
					nbrs = append(nbrs, want[c.r.IntN(len(want))].other)
				}
				for _, nbr := range nbrs {
					var into []travEntry
					for _, e := range want {
						if e.other == nbr {
							into = append(into, e)
						}
					}
					tc.InitInto(c.ctx, c.snap, n, dir, types, nbr)
					if got := read(); !travEqual(got, into) {
						c.t.Errorf("kernelconf: RelTraversalCursor.InitInto(node %d, dir %d, types %v, nbr %d) = %v, want %v", n, dir, types, nbr, got, into)
					}
				}
			}
		}
	}
}

// travEqual compares traversals on the fields the kernel reports.
func travEqual(got, want []travEntry) bool {
	return slices.EqualFunc(got, want, func(a, b travEntry) bool {
		return a.typ == b.typ && a.other == b.other && a.rel == b.rel && a.dir == b.dir
	})
}

// counts checks CountCursor node counts per label and relationship counts
// per (start label, type, end label), each label and type also as "any",
// against a recount of the model. A declined count (D24) is not compared.
func (c *checker) counts() {
	cc := c.k.Counts(c.snap, nil)
	labelOf := map[uint64][]string{}
	labels := map[string]struct{}{}
	for _, id := range c.v.NodeIDs() {
		n, _ := c.v.Node(id)
		labelOf[id] = n.Labels
		for _, l := range n.Labels {
			labels[l] = struct{}{}
		}
	}
	types := map[string]struct{}{}
	for _, id := range c.v.RelIDs() {
		rel, _ := c.v.Rel(id)
		types[rel.Type] = struct{}{}
	}
	const anyName = ""
	ls := append([]string{anyName}, sortedKeys(labels)...)
	ts := append([]string{anyName}, sortedKeys(types)...)
	labelTok := func(l string) uint32 {
		if l == anyName {
			return count.AnyLabel
		}
		tok, ok := c.token(record.TokenLabel, l)
		if !ok {
			c.t.Fatalf("kernelconf: label %q has no token", l)
		}
		return tok
	}
	has := func(id uint64, l string) bool { return l == anyName || slices.Contains(labelOf[id], l) }
	for _, l := range ls {
		want := 0
		for id := range labelOf {
			if has(id, l) {
				want++
			}
		}
		got, exact, err := cc.Nodes(c.ctx, labelTok(l))
		if err != nil {
			c.t.Fatalf("kernelconf: CountCursor.Nodes(%q): %v", l, err)
		}
		if exact && got != int64(want) {
			c.t.Errorf("kernelconf: CountCursor.Nodes(%q) = %d, want %d (recount)", l, got, want)
		}
	}
	for _, typ := range ts {
		ttok := uint32(count.AnyType)
		if typ != anyName {
			tok, ok := c.token(record.TokenRelType, typ)
			if !ok {
				c.t.Fatalf("kernelconf: type %q has no token", typ)
			}
			ttok = tok
		}
		for _, sl := range ls {
			for _, el := range ls {
				// The count store keeps T(start, type, end) only for a known
				// type; any-type triples are not asked.
				if typ == anyName && sl != anyName && el != anyName {
					continue
				}
				want := 0
				for _, id := range c.v.RelIDs() {
					rel, _ := c.v.Rel(id)
					if (typ == anyName || rel.Type == typ) && has(rel.Src, sl) && has(rel.Dst, el) {
						want++
					}
				}
				got, exact, err := cc.Relationships(c.ctx, labelTok(sl), ttok, labelTok(el))
				if err != nil {
					c.t.Fatalf("kernelconf: CountCursor.Relationships(%q, %q, %q): %v", sl, typ, el, err)
				}
				if exact && got != int64(want) {
					c.t.Errorf("kernelconf: CountCursor.Relationships(:%s, :%s, :%s) = %d, want %d (recount)", sl, typ, el, got, want)
				}
			}
		}
	}
}

// target is one entity an index covers and its value.
type target struct {
	id  uint64
	val value.PropertyValue
}

// seeks checks range and prefix seeks of every index the model declares.
func (c *checker) seeks() {
	sc := c.k.IndexSeekCursor()
	defer sc.Close()
	for _, spec := range c.v.Indexes() {
		ent, kind := index.EntityNode, record.TokenLabel
		if spec.Entity == record.SchemaRelationships {
			ent, kind = index.EntityRel, record.TokenRelType
		}
		tok, ok := c.token(kind, spec.Token)
		pk, pok := c.token(record.TokenPropKey, spec.PropKey)
		if !ok || !pok {
			continue
		}
		idx, usable := c.k.FindIndex(c.snap, ent, tok, pk)
		if !usable {
			continue // model.AssertEqual reports an index the snapshot cannot use
		}
		var targets []target
		if spec.Entity == record.SchemaRelationships {
			for _, id := range c.v.RelIDs() {
				rel, _ := c.v.Rel(id)
				if v, ok := rel.Props[spec.PropKey]; ok && rel.Type == spec.Token {
					targets = append(targets, target{id, v})
				}
			}
		} else {
			for _, id := range c.v.NodeIDs() {
				n, _ := c.v.Node(id)
				if v, ok := n.Props[spec.PropKey]; ok && slices.Contains(n.Labels, spec.Token) {
					targets = append(targets, target{id, v})
				}
			}
		}
		for _, q := range c.rangeQueries(targets) {
			want := q.match(targets)
			sc.SeekRange(c.ctx, c.snap, idx, q.lo, q.hi)
			var got []uint64
			for sc.Next() {
				got = append(got, sc.ID())
			}
			if err := sc.Err(); err != nil {
				c.t.Fatalf("kernelconf: IndexSeekCursor.SeekRange(%s, %s): %v", spec.Name, q, err)
			}
			slices.Sort(got)
			if !slices.Equal(got, want) {
				c.t.Errorf("kernelconf: IndexSeekCursor.SeekRange(%s, %s) = %v, want %v (brute force over %d entities)", spec.Name, q, got, want, len(targets))
			}
		}
	}
}

// rangeQuery is one range seek: both bounds of one class (numbers or
// strings), at most one of them unbounded.
type rangeQuery struct {
	lo, hi *index.Bound
	str    bool
	what   string
}

func (q rangeQuery) String() string { return q.what }

// numKey returns v as an exact number and true for an integer or a non-NaN
// float.
func numKey(v value.PropertyValue) (*big.Float, bool) {
	if i, ok := v.Int64(); ok {
		return new(big.Float).SetInt64(i), true
	}
	if f, ok := v.Float64(); ok && !math.IsNaN(f) {
		return new(big.Float).SetFloat64(f), true
	}
	return nil, false
}

// above reports whether a > b, two values of one class.
func above(a, b value.PropertyValue) bool {
	if x, ok := numKey(a); ok {
		y, _ := numKey(b)
		return x.Cmp(y) > 0
	}
	x, _ := a.String()
	y, _ := b.String()
	return x > y
}

// match returns the ids of targets inside q, ascending: openCypher range
// semantics compare numbers with numbers and strings with strings only.
func (q rangeQuery) match(targets []target) []uint64 {
	var out []uint64
	for _, tg := range targets {
		var lo, hi int // comparison of the value with each bound
		if q.str {
			s, ok := tg.val.String()
			if !ok {
				continue
			}
			if q.lo != nil {
				b, _ := q.lo.Value.String()
				lo = cmp.Compare(s, b)
			}
			if q.hi != nil {
				b, _ := q.hi.Value.String()
				hi = cmp.Compare(s, b)
			}
		} else {
			n, ok := numKey(tg.val)
			if !ok {
				continue
			}
			if q.lo != nil {
				b, _ := numKey(q.lo.Value)
				lo = n.Cmp(b)
			}
			if q.hi != nil {
				b, _ := numKey(q.hi.Value)
				hi = n.Cmp(b)
			}
		}
		if q.lo != nil && (lo < 0 || (lo == 0 && q.lo.Exclusive)) {
			continue
		}
		if q.hi != nil && (hi > 0 || (hi == 0 && q.hi.Exclusive)) {
			continue
		}
		out = append(out, tg.id)
	}
	slices.Sort(out)
	return out
}

// rangeQueries draws numeric and string range seeks with bounds taken from the
// targets' values, in ascending order three times in four (a reversed range is
// empty, so it cannot show an engine that is off by one at a bound), and prefix seeks [p, succ(p)) of ASCII string prefixes.
func (c *checker) rangeQueries(targets []target) []rangeQuery {
	var nums, strs []value.PropertyValue
	for _, tg := range targets {
		if _, ok := numKey(tg.val); ok {
			nums = append(nums, tg.val)
		}
		if _, ok := tg.val.String(); ok {
			strs = append(strs, tg.val)
		}
	}
	var out []rangeQuery
	bound := func(vals []value.PropertyValue) *index.Bound {
		if c.r.IntN(5) == 0 {
			return nil
		}
		return &index.Bound{Value: vals[c.r.IntN(len(vals))], Exclusive: c.r.IntN(2) == 0}
	}
	desc := func(b *index.Bound) string {
		if b == nil {
			return "unbounded"
		}
		return fmt.Sprintf("%#v excl=%t", b.Value, b.Exclusive)
	}
	for _, class := range []struct {
		vals []value.PropertyValue
		str  bool
	}{{nums, false}, {strs, true}} {
		if len(class.vals) == 0 {
			continue
		}
		for range 3 {
			q := rangeQuery{lo: bound(class.vals), hi: bound(class.vals), str: class.str}
			if q.lo != nil && q.hi != nil && c.r.IntN(4) != 0 && above(q.lo.Value, q.hi.Value) {
				q.lo, q.hi = q.hi, q.lo
			}
			if q.lo == nil && q.hi == nil {
				q.lo = &index.Bound{Value: class.vals[0]}
			}
			q.what = "lo " + desc(q.lo) + ", hi " + desc(q.hi)
			out = append(out, q)
		}
	}
	for _, v := range strs {
		s, _ := v.String()
		n := 0
		for n < len(s) && n < 3 && s[n] >= 0x20 && s[n] < 0x7E {
			n++
		}
		if n == 0 {
			continue
		}
		p := s[:1+c.r.IntN(n)]
		succ := p[:len(p)-1] + string(rune(p[len(p)-1]+1))
		out = append(out, rangeQuery{
			lo:   &index.Bound{Value: value.StringValue(p)},
			hi:   &index.Bound{Value: value.StringValue(succ), Exclusive: true},
			str:  true,
			what: "prefix " + strconv.Quote(p),
		})
		break
	}
	return out
}
