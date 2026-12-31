package bulk

// Tests of the node placement and the grouped spool (rmp #4257).
//
// Layer: short.

import (
	"bytes"
	"io"
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// TestRangeArithmetic: rangeOf, rangeStart and rangeSlots describe the same ranges, which grow
// from one page to maxRangePages.
func TestRangeArithmetic(t *testing.T) {
	testfw.Begin(t)
	want := uint64(0)
	for k := range 20 {
		if got := rangeStart(k); got != want {
			t.Fatalf("rangeStart(%d) = %d, want %d", k, got, want)
		}
		pages := uint64(min(1<<k, maxRangePages)) //nolint:gosec // G115: k < 20
		if got := rangeSlots(k); got != pages*record.NodeSlotsPerPage {
			t.Fatalf("rangeSlots(%d) = %d, want %d pages", k, got, pages)
		}
		want += rangeSlots(k)
		if rangeOf(rangeStart(k)) != k || rangeOf(want-1) != k {
			t.Fatalf("the ends of range %d are in ranges %d and %d", k, rangeOf(rangeStart(k)), rangeOf(want-1))
		}
	}
}

// placed is one node of a placement test.
type placed struct {
	id    uint64
	label uint32
	group int
}

// placeAll places n nodes whose labels draw returns, with room bytes.
func placeAll(t *testing.T, room int64, group bool, n int, draw func(i int) uint32) (*placement, []placed) {
	t.Helper()
	acct := sortAccount(t, 1<<40)
	p := newPlacement(acct, room, group)
	nodes := make([]placed, n)
	for i := range nodes {
		l := draw(i)
		id, g, err := p.take(l)
		if err != nil {
			t.Fatal(err)
		}
		nodes[i] = placed{id: id, label: l, group: g}
	}
	if used := acct.Used(); used > max(room, 0) {
		t.Fatalf("the placement holds %d bytes of a room of %d", used, room)
	}
	return p, nodes
}

// checkPlacement compares p with the nodes it placed: distinct ids, both translations, and
// segments in id order that yield every node once, in the order of its group's stream.
func checkPlacement(t *testing.T, p *placement, nodes []placed) {
	t.Helper()
	byID := make(map[uint64]int, len(nodes))
	streams := make([][]uint64, len(p.groups))
	for i, n := range nodes {
		pos := uint64(i) + 1 //nolint:gosec // G115: an index
		if j, dup := byID[n.id]; dup || n.id == 0 {
			t.Fatalf("node %d has id %d, as node %d", pos, n.id, j+1)
		}
		byID[n.id] = i
		streams[n.group] = append(streams[n.group], n.id)
		if id, ok := p.id(pos); !ok || id != n.id {
			t.Fatalf("id(%d) = %d, %v, want %d", pos, id, ok, n.id)
		}
		if got := p.position(n.id); got != pos {
			t.Fatalf("position(%d) = %d, want %d", n.id, got, pos)
		}
	}
	for _, pos := range []uint64{0, uint64(len(nodes)) + 1, 1 << 40} {
		if id, ok := p.id(pos); ok {
			t.Fatalf("id(%d) = %d for no node", pos, id)
		}
	}
	c := segmentCursor{p: p}
	next := uint64(0)
	seen := 0
	for s, ok := c.next(); ok; s, ok = c.next() {
		if s.base != next || s.used > s.size {
			t.Fatalf("segment %+v after id %d", s, next)
		}
		next = s.base + s.size
		for id := max(s.base, 1); id < s.base+s.used; id++ {
			if len(streams[s.group]) == 0 || streams[s.group][0] != id {
				t.Fatalf("segment %+v: id %d is not the next of its stream", s, id)
			}
			streams[s.group] = streams[s.group][1:]
			seen++
		}
	}
	if seen != len(nodes) {
		t.Fatalf("the segments hold %d nodes, want %d", seen, len(nodes))
	}
}

// TestPlacementRandom checks random streams under random rooms, from none to plenty: with little
// room the grouping ends in the middle of the stream.
func TestPlacementRandom(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	grouped, tailed := 0, 0
	for range 40 {
		labels := testfw.IntBetween(r, 1, 100)
		room := r.Int64N(4 * maxNodeGroups * groupCharge)
		if r.IntN(2) == 0 {
			// Groups, and room for a few blocks only.
			room = 2*minNodeGroups*groupCharge + r.Int64N(4*placeBlockCharge)
		}
		p, nodes := placeAll(t, room, true, testfw.IntBetween(r, 0, 30_000), func(int) uint32 { return skewed(r, labels) })
		checkPlacement(t, p, nodes)
		if len(p.groups) > 1 {
			grouped++
		}
		if p.tailed {
			tailed++
		}
	}
	t.Logf("%d placements with groups, %d that ran out of room", grouped, tailed)
}

// TestPlacementRoomEnds: when the room is used up, the nodes that follow keep the stream order,
// above all other ids.
func TestPlacementRoomEnds(t *testing.T) {
	testfw.Begin(t)
	room := int64(2*minNodeGroups*groupCharge + 2*labelCountCharge)
	p, nodes := placeAll(t, room, true, 400_000, func(i int) uint32 { return uint32(i%2) + 1 }) //nolint:gosec // G115: 1 or 2
	if !p.tailed || len(p.groups) != 3 {
		t.Fatalf("tailed %v with %d groups, want a tail and 3 groups", p.tailed, len(p.groups))
	}
	checkPlacement(t, p, nodes)
}

// TestPlacementStreamOrder: the ids are 1, 2, 3, … without grouping, with one label, and while
// no label fills a page.
func TestPlacementStreamOrder(t *testing.T) {
	testfw.Begin(t)
	const plenty = 64 << 20
	for _, tc := range []struct {
		name  string
		room  int64
		group bool
		n     int
		draw  func(i int) uint32
	}{
		{"off", plenty, false, 5000, func(i int) uint32 { return uint32(i % 3) }},                             //nolint:gosec // G115: < 3
		{"no room", 2*minNodeGroups*groupCharge - 1, true, 5000, func(i int) uint32 { return uint32(i % 3) }}, //nolint:gosec // G115: < 3
		{"one label", plenty, true, 50_000, func(int) uint32 { return 7 }},
		{"rare labels", plenty, true, 40 * nodesOwnGroup, func(i int) uint32 { return uint32(i % 40) }}, //nolint:gosec // G115: < 40
	} {
		t.Run(tc.name, func(t *testing.T) {
			testfw.Begin(t)
			p, nodes := placeAll(t, tc.room, tc.group, tc.n, tc.draw)
			for i, n := range nodes {
				if n.id != uint64(i)+1 { //nolint:gosec // G115: an index
					t.Fatalf("node %d has id %d", i+1, n.id)
				}
			}
			checkPlacement(t, p, nodes)
		})
	}
}

// TestPlacementManyLabels: 10 000 labels take no more than the room and the groups there are;
// labels that become frequent after rare ones still get a group.
func TestPlacementManyLabels(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	const rare = 10_000
	p, nodes := placeAll(t, 4<<20, true, 60_000, func(i int) uint32 {
		if i < rare || r.IntN(3) == 0 {
			return uint32(i % rare) //nolint:gosec // G115: < rare
		}
		return rare + 1 + r.Uint32N(4)
	})
	checkPlacement(t, p, nodes)
	if len(p.groups) != 5 {
		t.Fatalf("%d groups, want 5: the 4 frequent labels and the rest", len(p.groups))
	}
}

// skewed draws a label below n, small ones far more often.
func skewed(r *rand.Rand, n int) uint32 {
	f := r.Float64()
	return uint32(float64(n) * f * f * f)
}

// TestSpoolStreams: streams written in turns to one file read back whole, whatever the sizes of
// the writes, those that end at an extent's end included, and a second reading gives the same.
func TestSpoolStreams(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	f, err := osScratch(env.TempDir()).create("nodes", "spool")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }() // read only by then
	w := spoolFile{f: f}
	streams := make([]spoolStream, 5)
	want := make([][]byte, len(streams))
	put := func(i, n int) {
		b := make([]byte, n)
		for j := range b {
			b[j] = byte(r.Uint32())
		}
		want[i] = append(want[i], b...)
		if err := w.write(&streams[i], b); err != nil {
			t.Fatal(err)
		}
	}
	put(0, spoolPayloadBytes) // exactly one extent
	put(1, 2*spoolPayloadBytes)
	for range 300 {
		put(2+r.IntN(2), r.IntN(3000)) // stream 4 stays empty
	}
	put(3, 5*spoolExtentBytes)
	for i := range streams {
		if err := w.flush(&streams[i]); err != nil {
			t.Fatal(err)
		}
	}
	for pass := range 2 {
		for i := range streams {
			rd := streams[i].reader(f)
			got, err := io.ReadAll(&rd)
			if err != nil || !bytes.Equal(got, want[i]) {
				t.Fatalf("pass %d: stream %d: %d bytes (%v), want the %d written", pass, i, len(got), err, len(want[i]))
			}
		}
	}
}
