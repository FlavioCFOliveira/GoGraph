package record

import (
	"fmt"
	"hash/maphash"
	"math/rand/v2"
	"runtime"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestTokenCacheGrowsLinearly: what n new names allocate grows in proportion to n. Before
// rmp #4066 a name copied the 64th part of the names before it.
func TestTokenCacheGrowsLinearly(t *testing.T) {
	testfw.Begin(t)
	const most = 250 // bytes for each token, with the tables that were replaced
	for _, n := range []int{10_000, 65_536, 200_000} {
		names := make([]string, n)
		for i := range names {
			names[i] = fmt.Sprintf("k%06d", i)
		}
		var c tokenCache
		seed := maphash.MakeSeed()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		for i, name := range names {
			c.fill(nil, seed, Token{Name: name, ID: uint32(i) + FirstTokenID, Kind: TokenPropKey})
		}
		runtime.ReadMemStats(&after)
		if each := (after.TotalAlloc - before.TotalAlloc) / uint64(n); each > most {
			t.Errorf("%d names: %d bytes allocated for each, want at most %d", n, each, most)
		}
	}
}

// TestTokenCacheModel fills a cache in random order, with holes and refused
// reservations, and compares every answer with a map.
func TestTokenCacheModel(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	budget, err := memtrack.NewBudget(1<<20+int64(r.IntN(200_000)), 1<<19)
	if err != nil {
		t.Fatal(err)
	}
	acct, err := budget.Account("tokens")
	if err != nil {
		t.Fatal(err)
	}
	var c tokenCache
	seed := maphash.MakeSeed()
	want := map[uint32]string{}
	refused, known := 0, 0
	const ids = 40_000
	for range testfw.AtLeast(r, 20_000) {
		id := FirstTokenID + uint32(r.IntN(ids))
		tok := Token{Name: fmt.Sprintf("n%d", id), ID: id, Kind: TokenRelType, DenseThreshold: uint16(id % 200), EntryBytes: 16}
		before := acct.Refused()
		c.fill(acct, seed, tok)
		_, had := want[id]
		switch {
		case had:
			known++
		case acct.Refused() != before:
			refused++
		default:
			want[id] = tok.Name
		}
		got, ok := c.token(TokenRelType, id)
		if _, cached := want[id]; ok != cached || ok && got != tok {
			t.Fatalf("token %d: %+v, %t; want it cached: %t", id, got, ok, cached)
		}
	}
	for id := range uint32(ids + 200) {
		name := fmt.Sprintf("n%d", id)
		got, ok := c.lookup(seed, name)
		if _, cached := want[id]; ok != cached || ok && got != id {
			t.Fatalf("lookup %q: %d, %t; want it cached: %t", name, got, ok, cached)
		}
	}
	if len(want) == 0 || refused == 0 || known == 0 {
		t.Fatalf("vacuous: %d cached, %d refused, %d known", len(want), refused, known)
	}
	if acct.Used() != c.charged {
		t.Errorf("charged %d, the account holds %d", c.charged, acct.Used())
	}
	c.reset(acct)
	if _, ok := c.lookup(seed, "n1"); ok || acct.Used() != 0 {
		t.Errorf("after reset: found %t, %d bytes held", ok, acct.Used())
	}
	c.fill(nil, seed, Token{Name: "late", ID: 1})
	if _, ok := c.lookup(seed, "late"); ok {
		t.Error("a closed cache took a token")
	}
}

// TestTokenCacheReadersDuringGrowth: readers take no lock and never get a wrong answer
// while the tables grow; a name they found stays found.
func TestTokenCacheReadersDuringGrowth(t *testing.T) {
	env := testfw.Begin(t)
	const n = 20_000
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("name %d", i)
	}
	var c tokenCache
	seed := maphash.MakeSeed()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for g := range 4 {
		wg.Add(1)
		go func(r *rand.Rand) {
			defer wg.Done()
			seen := make([]bool, n)
			for {
				select {
				case <-stop:
					return
				default:
				}
				i := r.IntN(n)
				id, ok := c.lookup(seed, names[i])
				if ok && id != uint32(i)+FirstTokenID || !ok && seen[i] {
					t.Errorf("reader %d: %q gives %d, %t; found before: %t", g, names[i], id, ok, seen[i])
					return
				}
				if !ok {
					continue
				}
				seen[i] = true
				if tok, ok := c.token(TokenLabel, id); !ok || tok.Name != names[i] {
					t.Errorf("reader %d: token %d is %+v, %t", g, id, tok, ok)
					return
				}
			}
		}(env.Fork())
	}
	for i, name := range names {
		c.fill(nil, seed, Token{Name: name, ID: uint32(i) + FirstTokenID, Kind: TokenLabel})
	}
	close(stop)
	wg.Wait()
	for i, name := range names {
		if id, ok := c.lookup(seed, name); !ok || id != uint32(i)+FirstTokenID {
			t.Fatalf("%q: %d, %t", name, id, ok)
		}
	}
	if a := testing.AllocsPerRun(1000, func() { c.lookup(seed, names[7]) }); a != 0 {
		t.Errorf("a lookup allocates %v times", a)
	}
}
