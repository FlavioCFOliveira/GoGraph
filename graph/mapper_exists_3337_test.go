package graph

// mapper_exists_3337_test.go — [Mapper.Exists] answers exactly what
// [Mapper.Resolve] answers, and takes no lock on a shard with no hole and no
// tail (rmp #3337).
//
// Layer: short.

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// assertExistsAgrees checks every id of every shard up to a little past its end,
// plus an id far beyond it, against Resolve.
func assertExistsAgrees(t interface{ Fatalf(string, ...any) }, m *Mapper[string]) {
	for shard := range m.shards {
		s := &m.shards[shard]
		s.mu.RLock()
		end := s.endLocked()
		s.mu.RUnlock()
		for idx := uint64(0); idx < end+3; idx++ {
			id := packNodeID(uint64(shard), idx)
			if _, ok := m.Resolve(id); ok != m.Exists(id) {
				t.Fatalf("shard %d idx %d: Exists = %v, Resolve ok = %v", shard, idx, m.Exists(id), ok)
			}
		}
		if id := packNodeID(uint64(shard), end+1000); m.Exists(id) {
			t.Fatalf("shard %d: Exists(%d) past the end = true", shard, end+1000)
		}
	}
}

// TestMapperExists_MatchesResolve drives a mapper through every mutation that
// changes which ids resolve — interning, releasing (holes, trailing-hole cuts,
// tails), re-placing — and a restore with holes, and checks Exists against
// Resolve for every id after each step.
func TestMapperExists_MatchesResolve(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		m := NewMapper[string]()
		type bound struct {
			k  string
			id NodeID
		}
		var live, released []bound
		next := 0
		for step := range rapid.IntRange(1, 60).Draw(rt, "steps") {
			switch op := rapid.IntRange(0, 3).Draw(rt, fmt.Sprintf("op%d", step)); {
			case op <= 1 || len(live) == 0:
				for range rapid.IntRange(1, 300).Draw(rt, fmt.Sprintf("n%d", step)) {
					k := fmt.Sprintf("k%d", next)
					next++
					live = append(live, bound{k, m.Intern(k)})
				}
			case op == 2:
				i := rapid.IntRange(0, len(live)-1).Draw(rt, fmt.Sprintf("rel%d", step))
				if !m.Unplace(live[i].k, live[i].id) {
					rt.Fatalf("Unplace(%v) = false", live[i])
				}
				released = append(released, live[i])
				live = append(live[:i], live[i+1:]...)
			default:
				if len(released) == 0 {
					continue
				}
				i := rapid.IntRange(0, len(released)-1).Draw(rt, fmt.Sprintf("place%d", step))
				if placed, err := m.PlaceUnborn(released[i].k, released[i].id); err != nil || !placed {
					rt.Fatalf("PlaceUnborn(%v) = %v, %v", released[i], placed, err)
				}
				live = append(live, released[i])
				released = append(released[:i], released[i+1:]...)
			}
			assertExistsAgrees(rt, m)
		}
		// A restore with holes: every other live id.
		var entries []MapperEntry[string]
		for i, b := range live {
			if i%2 == 0 {
				entries = append(entries, MapperEntry[string]{Key: b.k, ID: b.id})
			}
		}
		r := NewMapper[string]()
		if err := r.LoadFrom(entries, nil); err != nil {
			rt.Fatal(err)
		}
		assertExistsAgrees(rt, r)
	})
}

// TestMapperExists_TakesNoLockOnADenseShard is the acceptance test of rmp
// #3337: with a shard's lock held for writing, Exists on that shard still
// answers — it takes no lock — while on a shard with a hole it waits for the
// lock, because only the locked Resolve can classify a hole.
func TestMapperExists_TakesNoLockOnADenseShard(t *testing.T) {
	m := NewMapper[string]()
	ids := make([]NodeID, 2000)
	for i := range ids {
		ids[i] = m.Intern(fmt.Sprintf("k%d", i))
	}
	id := ids[0]
	shard, _ := unpackNodeID(id)
	s := &m.shards[shard]

	s.mu.Lock()
	done := make(chan bool, 1)
	go func() { done <- m.Exists(id) && !m.Exists(packNodeID(shard, 1<<40)) }()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("Exists answered wrongly with the shard locked")
		}
	case <-time.After(10 * time.Second):
		s.mu.Unlock()
		t.Fatal("Exists blocked on the shard's lock")
	}
	s.mu.Unlock()

	// A hole in the shard routes Exists through Resolve's read lock.
	var victim NodeID
	var victimKey string
	for i, other := range ids[1:] {
		if sh, _ := unpackNodeID(other); sh == shard {
			victim, victimKey = other, fmt.Sprintf("k%d", i+1)
			break
		}
	}
	if victimKey == "" {
		t.Fatal("no second id in the shard")
	}
	if !m.Unplace(victimKey, victim) {
		t.Fatal("Unplace = false")
	}
	if m.Exists(victim) || !m.Exists(id) {
		t.Fatalf("after release: Exists(victim) = %v, Exists(id) = %v", m.Exists(victim), m.Exists(id))
	}
	s.mu.Lock()
	var wg sync.WaitGroup
	wg.Add(1)
	answered := make(chan struct{})
	go func() {
		defer wg.Done()
		_ = m.Exists(id)
		close(answered)
	}()
	select {
	case <-answered:
		s.mu.Unlock()
		t.Fatal("Exists answered on a shard with a hole without the lock")
	case <-time.After(50 * time.Millisecond):
	}
	s.mu.Unlock()
	wg.Wait()
}

// TestMapperExists_MatchesResolveOnTails releases whole shards, so the keys
// interned afterwards start a tail past the cut (rmp #3121), and checks Exists
// against Resolve on every id.
func TestMapperExists_MatchesResolveOnTails(t *testing.T) {
	m := NewMapper[string]()
	const n = 40000
	ids := make([]NodeID, n)
	for i := range ids {
		ids[i] = m.Intern(fmt.Sprintf("k%d", i))
	}
	for i, id := range ids {
		if (i >= n/2 || i%5 == 1) && !m.Unplace(fmt.Sprintf("k%d", i), id) {
			t.Fatalf("Unplace(k%d) = false", i)
		}
	}
	for i := range 3000 {
		m.Intern(fmt.Sprintf("new%d", i))
	}
	tails := 0
	for i := range m.shards {
		if m.shards[i].tailLen != 0 {
			tails++
		}
	}
	if tails == 0 {
		t.Fatal("no shard started a tail; the test does not cover tails")
	}
	assertExistsAgrees(t, m)
}
