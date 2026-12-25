package storecheck

// The memory of out-of-line values and the single walk for the entries of an entity
// (rmp #4064) must not change what a check finds, whatever is damaged. The tests compare
// them with the plain way, which reads every value of every version: version by version,
// because a finding needs all versions of an entity to agree and so hides most mistakes.

import (
	"bytes"
	"encoding/binary"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/store/btree"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

// historyFixture returns the checker of a store whose nodes and relationships have an
// indexed value out of line that several versions in a row name, beside others.
func historyFixture(t *testing.T, env *testfw.Env) *checker {
	t.Helper()
	ctx := t.Context()
	b := simBackend(t, env)
	o := openStore(t, env, b)
	g := o.Paged()
	for _, s := range []paged.IndexSpec{
		{Name: "n", Token: "L", PropKey: "v", Entity: record.SchemaNodes, Kind: 2},
		{Name: "r", Token: "R", PropKey: "v", Entity: record.SchemaRelationships, Kind: 2},
	} {
		if _, err := g.CreateIndex(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	g.Components().Purger.Close() // the history stays
	update := func(fn func(tx *paged.Tx[string, int64]) error) {
		t.Helper()
		if err := g.Update(ctx, fn); err != nil {
			t.Fatal(err)
		}
	}
	n := 0
	big := func() value.PropertyValue { // chains of a head run, of a run and a page, and of two whole pages
		n++
		s := string(rune('a'+n%26)) + strings.Repeat(string(rune('a'+n%7)), []int{3000, 9000, 20000, 2*record.ChainPayloadBytes - 4}[n%4])
		if n%5 == 0 {
			return value.BytesValue([]byte(s))
		}
		return value.StringValue(s)
	}
	ids := make([]uint64, 3)
	update(func(tx *paged.Tx[string, int64]) error {
		for i := range ids {
			var err error
			if ids[i], err = tx.CreateNode(ctx, []string{"L"}, []paged.Property{{Key: "c", Value: value.Int64Value(0)}, {Key: "other", Value: big()}, {Key: "v", Value: big()}}); err != nil {
				return err
			}
		}
		return nil
	})
	for k := range 4 {
		update(func(tx *paged.Tx[string, int64]) error {
			for i, id := range ids {
				// The second value comes after the label has gone and goes before it is
				// back, so that no version has both.
				if k == 1 {
					if _, err := tx.RemoveLabel(ctx, id, "L"); err != nil {
						return err
					}
				}
				if err := tx.SetNodeProperty(ctx, id, "v", big()); err != nil {
					return err
				}
				if k == 2 {
					if _, err := tx.AddLabel(ctx, id, "L"); err != nil {
						return err
					}
				}
				if _, err := tx.CreateRel(ctx, id, ids[(i+1)%len(ids)], []string{"R", "S"}[k%2], 1, []paged.Property{{Key: "v", Value: big()}}); err != nil {
					return err
				}
			}
			return nil
		})
		for i := range 2 {
			update(func(tx *paged.Tx[string, int64]) error {
				for _, id := range ids {
					if err := tx.SetNodeProperty(ctx, id, "c", value.Int64Value(int64(i))); err != nil {
						return err
					}
				}
				return nil
			})
		}
	}
	closeStore(t, o)
	c := newChecker(ctx, b.input(), LevelCrossRef) // not inspect, which closes the files
	t.Cleanup(c.close)
	if err := c.run(); err != nil || !c.rep.OK() {
		t.Fatalf("%v\n%s", err, c.rep)
	}
	return c
}

// plainKeyPart is propKeyPart without the memory: record.DecodeProps reads every value.
func plainKeyPart(c *checker, block []byte, owner uint64, cr chainReader, key uint32) (part string, ok bool, err error) {
	props, err := record.DecodeProps(c.ctx, block, owner, cr, nil)
	if err != nil {
		return "", false, err
	}
	v, has := propOf(props, key)
	if !has {
		return "", false, nil
	}
	if k, _, err := index.AppendEntryKey(nil, v, owner); err == nil {
		return string(k[:len(k)-8]), true, nil
	}
	return "", false, nil // a value that an index does not hold
}

// blockVersion is the property block of one version of a node or a relationship.
type blockVersion struct {
	id     uint64
	block  []byte
	tokens []uint32 // the labels, or the type
	entity record.SchemaEntity
}

func blockVersions(t *testing.T, c *checker) (out []blockVersion) {
	t.Helper()
	for i := range c.s2.nodes {
		r := &c.s2.nodes[i]
		c.nodeVersions(r, func(v nodeVersion, inserted bool) bool {
			if !inserted {
				_, labels, block, _, reason := c.nodeBlock(r.id, v, false)
				if reason != "" {
					t.Fatal(reason)
				}
				out = append(out, blockVersion{r.id, block, labels, record.SchemaNodes})
			}
			return !inserted
		})
	}
	for i := range c.s2.rels {
		r := &c.s2.rels[i]
		c.relVersions(r, func(v relVersion, inserted bool) bool {
			if !inserted {
				_, block, _, reason := c.relBlock(r.id, &v, false)
				if reason != "" {
					t.Fatal(reason)
				}
				out = append(out, blockVersion{r.id, block, []uint32{v.slot.Type}, record.SchemaRelationships})
			}
			return !inserted
		})
	}
	return out
}

// damageBlock changes one property block: a reference to a chain gets another page, length
// or kind, or any byte another value.
func damageBlock(r *rand.Rand, block []byte, refs []record.ChainRef) []byte {
	out := bytes.Clone(block)
	var at []int
	for _, ref := range refs {
		for off := 0; ; {
			i := bytes.Index(out[off:], record.AppendChainRef(nil, ref))
			if i < 0 {
				break
			}
			at = append(at, off+i)
			off += i + 1
		}
	}
	if len(at) == 0 || r.IntN(8) == 0 {
		out[r.IntN(len(out))] ^= byte(1 + r.IntN(255))
		return out
	}
	i := at[r.IntN(len(at))]
	other := refs[r.IntN(len(refs))]
	switch r.IntN(4) {
	case 0:
		copy(out[i:], record.AppendChainRef(nil, other))
	case 1:
		binary.LittleEndian.PutUint64(out[i:], uint64(other.Ptr))
	case 2:
		binary.LittleEndian.PutUint64(out[i+8:], binary.LittleEndian.Uint64(out[i+8:])+uint64(r.IntN(5))-2)
	default:
		out[i-1] = byte(1+r.IntN(8)) | 0x80 // the kind, still out of line
	}
	return out
}

func sameKeyPart(t *testing.T, c *checker, v blockVersion, cr chainReader, key uint32) (readable bool) {
	t.Helper()
	part, ok, err := c.propKeyPart(v.block, v.id, cr, key)
	want, wantOK, wantErr := plainKeyPart(c, v.block, v.id, cr, key)
	if (err == nil) != (wantErr == nil) || err != nil && err.Error() != wantErr.Error() || part != want || ok != wantOK {
		t.Fatalf("entity %d, property %d, retiredOK %v, block %x:\n%.40q %v %v\nwithout the memory\n%.40q %v %v", v.id, key, cr.retiredOK, v.block, part, ok, err, want, wantOK, wantErr)
	}
	return err == nil
}

func TestValueMemoryKeepsTheResultOfEveryVersion(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	c := historyFixture(t, env)
	c.s3.values = valueMemo{}
	versions := blockVersions(t, c)
	var refs []record.ChainRef
	keys := []uint32{record.NoPropKey}
	for _, v := range versions {
		for it := record.NewPropIter(v.block); it.Next(); {
			e := it.Entry()
			if e.OutOfLine && !slices.Contains(refs, e.Chain) {
				refs = append(refs, e.Chain)
			}
			if !slices.Contains(keys, e.Key) {
				keys = append(keys, e.Key)
			}
		}
	}
	if len(versions) < 50 || len(refs) < 20 || len(refs) > len(versions) {
		t.Fatalf("the fixture has %d versions that name %d chains", len(versions), len(refs))
	}
	for range 2 { // the second round finds all values in the memory
		for _, v := range versions {
			for _, key := range keys {
				if !sameKeyPart(t, c, v, chainReader{c: c}, key) {
					t.Fatalf("a version of entity %d is not readable", v.id)
				}
			}
		}
	}
	if n := len(c.s3.values.m); n != len(refs) {
		t.Fatalf("%d values in the memory, want %d", n, len(refs))
	}
	readable := 0
	const rounds = 4000
	for range rounds {
		v := versions[r.IntN(len(versions))]
		if r.IntN(6) == 0 {
			v.id = versions[r.IntN(len(versions))].id // the chains of another owner
		} else {
			v.block = damageBlock(r, v.block, refs)
		}
		if sameKeyPart(t, c, v, chainReader{c: c, retiredOK: r.IntN(2) == 0}, keys[r.IntN(len(keys))]) {
			readable++
		}
	}
	if readable < rounds/50 || readable > rounds*9/10 {
		t.Fatalf("%d of %d damaged versions are readable: the damage tests little", readable, rounds)
	}
}

// TestValueMemoryKnowsRetiredPages: a value read by a caller that accepts RETIRED pages is
// not a readable one for a caller that does not.
func TestValueMemoryKnowsRetiredPages(t *testing.T) {
	env := testfw.Begin(t)
	c := historyFixture(t, env)
	c.s3.values = valueMemo{}
	const k = pagefile.FileKindProps
	for _, v := range blockVersions(t, c) {
		for it := record.NewPropIter(v.block); it.Next(); {
			e := it.Entry()
			if !e.OutOfLine || e.Chain.Packed() {
				continue
			}
			c.s2.space[k][e.Chain.Page()] = pagefile.SpaceRetired
			if !sameKeyPart(t, c, v, chainReader{c: c, retiredOK: true}, e.Key) || sameKeyPart(t, c, v, chainReader{c: c}, e.Key) {
				t.Fatal("a RETIRED page is not told apart")
			}
			return
		}
	}
	t.Fatal("no chain of whole pages")
}

// TestStaleEntriesAreJudgedOneByOne compares justifiedEntries with a search through all
// versions for each entry: those of the indexes, those that would belong to a version
// without the token of the index, and changed ones.
func TestStaleEntriesAreJudgedOneByOne(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	c := historyFixture(t, env)
	versions := blockVersions(t, c)
	for _, sd := range c.indexed() {
		d := &sd.def
		justified := map[string]bool{} // by key
		var ents []entry
		for _, v := range versions {
			if v.entity != d.Entity {
				continue
			}
			part, ok, err := plainKeyPart(c, v.block, v.id, chainReader{c: c}, d.PropKeyID)
			if err != nil || !ok {
				t.Fatalf("a version of entity %d: %v %v", v.id, ok, err)
			}
			key := binary.BigEndian.AppendUint64([]byte(part), v.id)
			ents = append(ents, entry{key: key})
			justified[string(key)] = justified[string(key)] || slices.Contains(v.tokens, d.TokenID)
		}
		for _, e := range c.tree(d.TreeID) {
			if !justified[string(e.key)] {
				t.Fatalf("index %q: no version for an entry of a sound store", d.Name)
			}
		}
		sound := len(ents)
		for range 3 * sound {
			key := bytes.Clone(ents[r.IntN(sound)].key)
			switch o := ents[r.IntN(sound)].key; r.IntN(3) {
			case 0: // the value of another entity
				copy(key[len(key)-8:], o[len(o)-8:])
			case 1:
				key[r.IntN(len(key))] ^= byte(1 + r.IntN(255))
			default:
				key = key[r.IntN(len(key)):]
			}
			ents = append(ents, entry{key: key})
		}
		r.Shuffle(len(ents), func(i, j int) { ents[i], ents[j] = ents[j], ents[i] })
		want := map[string]btree.EntryFlags{string(ents[0].key): 0} // one that a live value justifies
		got, err := c.justifiedEntries(d, ents, want)
		if err != nil {
			t.Fatal(err)
		}
		yes := 0
		for i, e := range ents {
			if _, live := want[string(e.key)]; live {
				continue
			}
			if got[i] != justified[string(e.key)] {
				t.Fatalf("index %q, entry %.20x of %d bytes: justified %v, want %v", d.Name, e.key, len(e.key), got[i], !got[i])
			}
			if got[i] {
				yes++
			}
		}
		if yes == 0 || yes == len(ents)-1 {
			t.Fatalf("index %q: %d of %d entries are justified", d.Name, yes, len(ents))
		}
	}
}

func TestValueMemoryIsBounded(t *testing.T) {
	testfw.Begin(t)
	var vm valueMemo
	for i := range 3 * valueMemoBytes / 1024 {
		vm.put(valueRef{owner: uint64(i)}, valueKey{part: strings.Repeat("k", 1024)})
		vm.put(valueRef{owner: uint64(i)}, valueKey{}) // in place of the other
		vm.put(valueRef{owner: uint64(i)}, valueKey{part: strings.Repeat("k", 1024)})
		if vm.bytes > valueMemoBytes || vm.bytes != len(vm.m)*(valueMemoEntry+1024) {
			t.Fatalf("%d bytes for %d values", vm.bytes, len(vm.m))
		}
	}
}
