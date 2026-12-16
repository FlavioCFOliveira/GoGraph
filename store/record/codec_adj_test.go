package record

import (
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"slices"
	"testing"
)

func TestThresholdsAndGroupHeader(t *testing.T) {
	if Threshold(16) != 255 || Threshold(24) != 170 || Threshold(20) != 0 {
		t.Fatalf("T(t) = %d/%d/%d, want 255/170/0 (§8.6)", Threshold(16), Threshold(24), Threshold(20))
	}
	g := GroupHeader{Type: 0xDEADBEEF, NOut: 1023, NLoop: 5, NIn: 513}
	w := g.word()
	if w != 0xDEADBEEF|1023<<32|5<<42|513<<52 {
		t.Fatalf("group header word %#x does not match §8.5 bits", w)
	}
	if d, err := groupHeaderFromWord(w); err != nil || d != g {
		t.Fatalf("groupHeaderFromWord = %+v, %v", d, err)
	}
	if _, err := groupHeaderFromWord(w | 1<<62); !errors.Is(err, ErrCorrupt) {
		t.Fatal("reserved group header bit accepted")
	}
}

// adjModel is the reference model of one node's inline adjacency: per type,
// per direction, the sorted (nbr, relID, weight) entries.
type adjModel map[uint32]map[Dir][]AdjEntry

func (m adjModel) insert(ty uint32, d Dir, e AdjEntry) {
	if m[ty] == nil {
		m[ty] = map[Dir][]AdjEntry{}
	}
	s := m[ty][d]
	i, _ := slices.BinarySearchFunc(s, e, cmpEntry)
	m[ty][d] = slices.Insert(s, i, e)
}

func cmpEntry(a, b AdjEntry) int {
	switch {
	case a.Nbr != b.Nbr:
		return cmpU64(a.Nbr, b.Nbr)
	default:
		return cmpU64(a.RelID, b.RelID)
	}
}

// TestAdjacencyAgainstModel applies random inserts, removals and weight
// changes to an inline block and to the model, and checks after every step
// that the block re-parses (§8.5 invariants) and matches the model, in
// canonical order (type, dir, nbr, relID).
func TestAdjacencyAgainstModel(t *testing.T) {
	const owner = 500
	for _, eb := range []int{InlineEntryBytes, InlineEntryBytesWeighted} {
		rng := rand.New(rand.NewPCG(1, uint64(eb))) //nolint:gosec // G404: deterministic seeded test workload, not a secret
		blk := EmptyAdjBlock(eb)
		model := adjModel{}
		var rel uint64 = 1
		for step := range 600 {
			ty := uint32(rng.IntN(4) * 3)
			d := Dir(rng.IntN(3))
			switch op := rng.IntN(10); {
			case op < 6:
				e := AdjEntry{Nbr: uint64(rng.IntN(20)), RelID: rel}
				if d == DirLoop {
					e.Nbr = owner
				}
				if eb == InlineEntryBytesWeighted {
					e.Weight = rng.Uint64()
				}
				rel++
				nb, err := InsertAdjEntry(nil, blk, owner, ty, d, e)
				if errors.Is(err, ErrGroupFull) {
					continue
				}
				if err != nil {
					t.Fatalf("step %d insert: %v", step, err)
				}
				blk = nb
				model.insert(ty, d, e)
			case op < 9:
				s := model[ty][d]
				if len(s) == 0 {
					continue
				}
				i := rng.IntN(len(s))
				nb, ok, err := RemoveAdjEntry(nil, blk, ty, d, s[i].Nbr, s[i].RelID)
				if err != nil || !ok {
					t.Fatalf("step %d remove: %v, %v", step, ok, err)
				}
				blk = nb
				model[ty][d] = slices.Delete(s, i, i+1)
			default:
				s := model[ty][d]
				if len(s) == 0 || eb != InlineEntryBytesWeighted {
					continue
				}
				i := rng.IntN(len(s))
				nb, ok, err := SetAdjWeight(nil, blk, ty, d, s[i].Nbr, s[i].RelID, uint64(step))
				if err != nil || !ok {
					t.Fatalf("step %d set weight: %v, %v", step, ok, err)
				}
				blk = nb
				s[i].Weight = uint64(step)
			}
			checkAgainstModel(t, blk, model, owner)
		}
	}
}

func checkAgainstModel(t *testing.T, blk AdjBlock, model adjModel, owner uint64) {
	t.Helper()
	p, err := ParseAdjBlock(blk.Bytes(), blk.GroupCount(), blk.EntryBytes(), owner)
	if err != nil {
		t.Fatalf("ParseAdjBlock: %v", err)
	}
	var types []uint32
	for ty, dirs := range model {
		if len(dirs[DirOut])+len(dirs[DirLoop])+len(dirs[DirIn]) > 0 {
			types = append(types, ty)
		}
	}
	slices.Sort(types)
	var got []uint32
	for g := range p.Groups() {
		got = append(got, g.Type())
		for d := DirOut; d <= DirIn; d++ {
			want := model[g.Type()][d]
			if g.Len(d) != len(want) {
				t.Fatalf("type %d dir %d: %d entries, model %d", g.Type(), d, g.Len(d), len(want))
			}
			for i := range want {
				if g.Entry(d, i) != want[i] {
					t.Fatalf("type %d dir %d entry %d = %+v, model %+v", g.Type(), d, i, g.Entry(d, i), want[i])
				}
				if e, ok := g.Lookup(d, want[i].Nbr, want[i].RelID); !ok || e != want[i] {
					t.Fatalf("Lookup miss for %+v", want[i])
				}
			}
		}
		// Directed cursors return LOOP for both directions; Both returns each once.
		var n int
		for range g.Entries(Both) {
			n++
		}
		if n != g.Header().Count() {
			t.Fatalf("Both yields %d of %d", n, g.Header().Count())
		}
	}
	if !slices.Equal(got, types) {
		t.Fatalf("group types %v, model %v", got, types)
	}
}

func TestAdjacencyMutationErrors(t *testing.T) {
	blk := EmptyAdjBlock(InlineEntryBytes)
	if _, err := InsertAdjEntry(nil, blk, 1, 1, DirLoop, AdjEntry{Nbr: 2}); !errors.Is(err, ErrInvalidNode) {
		t.Fatalf("LOOP naming another node: %v", err)
	}
	if _, err := InsertAdjEntry(nil, blk, 1, 1, DirOut, AdjEntry{Nbr: 2, Weight: 1}); !errors.Is(err, ErrInvalidNode) {
		t.Fatalf("weight on an unweighted block: %v", err)
	}
	if _, err := InsertAdjEntry(nil, blk, 1, 1, Dir(3), AdjEntry{}); !errors.Is(err, ErrInvalidNode) {
		t.Fatalf("direction 3: %v", err)
	}
	if _, _, err := SetAdjWeight(nil, blk, 1, DirOut, 1, 1, 1); !errors.Is(err, ErrInvalidNode) {
		t.Fatalf("SetAdjWeight on an unweighted block: %v", err)
	}
	var err error
	for i := range uint64(255) {
		if blk, err = InsertAdjEntry(nil, blk, 1, 7, Dir(i%3), AdjEntry{Nbr: map[bool]uint64{true: 1, false: i + 10}[i%3 == 1], RelID: i}); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if _, err := InsertAdjEntry(nil, blk, 1, 7, DirIn, AdjEntry{Nbr: 99, RelID: 999}); !errors.Is(err, ErrGroupFull) {
		t.Fatalf("256th entry: %v, want ErrGroupFull at T(t) = 255", err)
	}
	if _, err := InsertAdjEntry(nil, blk, 1, 7, DirOut, AdjEntry{Nbr: 10, RelID: 0}); !errors.Is(err, ErrGroupFull) && !errors.Is(err, ErrDuplicateEntry) {
		t.Fatalf("duplicate into a full group: %v", err)
	}
	if nb, ok, err := RemoveAdjGroup(nil, blk, 7); err != nil || !ok || nb.GroupCount() != 0 || len(nb.Bytes()) != 0 {
		t.Fatalf("RemoveAdjGroup = %d groups, %v, %v", nb.GroupCount(), ok, err)
	}
	small, _ := InsertAdjEntry(nil, EmptyAdjBlock(16), 1, 3, DirOut, AdjEntry{Nbr: 5, RelID: 6})
	if _, err := InsertAdjEntry(nil, small, 1, 3, DirOut, AdjEntry{Nbr: 5, RelID: 6}); !errors.Is(err, ErrDuplicateEntry) {
		t.Fatalf("duplicate: %v", err)
	}
	if nb, ok, err := RemoveAdjEntry(nil, small, 3, DirIn, 5, 6); err != nil || ok || nb.GroupCount() != 1 {
		t.Fatalf("remove from the wrong segment = %v, %v", ok, err)
	}
}

func TestParseAdjBlockRejections(t *testing.T) {
	grp := func(hdr uint64, entries ...uint64) []byte {
		b := binary.LittleEndian.AppendUint64(nil, hdr)
		for _, e := range entries {
			b = binary.LittleEndian.AppendUint64(b, e)
		}
		return b
	}
	tests := []struct {
		name   string
		b      []byte
		groups int
	}{
		{"empty group", grp(5), 1},
		{"entries beyond body", grp(5|2<<32, 1, 1), 1},
		{"trailing bytes", append(grp(5|1<<32, 1, 1), 0), 1},
		{"types not ascending", append(grp(5|1<<32, 1, 1), grp(5|1<<32, 2, 2)...), 2},
		{"segment unsorted", grp(5|2<<32, 9, 1, 3, 2), 1},
		{"segment duplicate", grp(5|2<<32, 3, 1, 3, 1), 1},
		{"loop names another node", grp(5|1<<42, 8, 1), 1},
		{"reserved bits", grp(5|1<<32|1<<63, 1, 1), 1},
		{"count above T(t)", grp(5 | 256<<32), 1},
		{"header beyond body", nil, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseAdjBlock(tt.b, tt.groups, InlineEntryBytes, 42); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("ParseAdjBlock = %v, want ErrCorrupt", err)
			}
		})
	}
	if _, err := ParseAdjBlock(nil, 0, 20, 1); !errors.Is(err, ErrInvalidNode) {
		t.Fatalf("entry width 20: %v", err)
	}
	if b, err := ParseAdjBlock(grp(5|1<<42, 42, 1), 1, InlineEntryBytes, 42); err != nil || b.GroupCount() != 1 {
		t.Fatalf("valid loop group: %v", err)
	}
}
