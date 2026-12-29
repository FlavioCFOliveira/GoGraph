package memory_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/memtrack"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
)

// budgetModel is the reference model of a memtrack.Budget's metadata
// accounts: per-account usage and refusals against the shared remainder.
type budgetModel struct {
	shared  int64 // 0: tracking only
	used    []int64
	refused []uint64
}

func (m *budgetModel) sum() int64 {
	var s int64
	for _, u := range m.used {
		s += u
	}
	return s
}

// reserve applies a reservation of n bytes by account i and reports whether
// it succeeds.
func (m *budgetModel) reserve(i int, n int64) bool {
	if n <= 0 {
		return true
	}
	if m.shared > 0 && m.sum()+n > m.shared {
		m.refused[i]++
		return false
	}
	m.used[i] += n
	return true
}

// release applies a release of n bytes by account i (clamped to its usage).
func (m *budgetModel) release(i int, n int64) {
	if n > 0 {
		m.used[i] -= min(n, m.used[i])
	}
}

// drawAmount draws a reservation size biased to the boundaries of free bytes:
// exactly what is free, one above it, zero or negative, and small and large
// values.
func drawAmount(r *rand.Rand, free, shared int64) int64 {
	switch r.IntN(8) {
	case 0, 1:
		return free
	case 2:
		return free + 1
	case 3:
		return -r.Int64N(3)
	case 4:
		return 1
	}
	return 1 + r.Int64N(max(shared/3, 1))
}

// TestBudgetModel: on budgets of random total and page-cache reservation
// (and a tracking-only budget), random Reserve and Release calls on up to six
// metadata accounts equal the model after every call: a reservation succeeds
// exactly when it fits the shared remainder, a refusal wraps
// memtrack.ErrPoolExhausted, counts on the account and changes no balance,
// an over-release is clamped to the account's usage, and no account, pool or
// metadata total is ever negative. The account catalogue refuses an empty,
// reserved or repeated name, and a 65th account with ErrPoolExhausted.
func TestBudgetModel(t *testing.T) {
	testfw.Begin(t)
	testfw.Iterate(t, func(t *testing.T, env *testfw.Env) {
		r := env.Rand()
		for _, tracking := range []bool{false, true} {
			total, pc := int64(0), int64(0)
			if !tracking {
				total = int64(testfw.IntBetween(r, 1<<10, 1<<24))
				pc = r.Int64N(total)
			}
			b, err := memtrack.NewBudget(total, pc)
			if err != nil {
				t.Fatalf("NewBudget(%d, %d): %v", total, pc, err)
			}
			m := &budgetModel{shared: total - pc}
			if b.Total() != total || b.PageCacheBytes() != pc || b.Shared() != m.shared {
				t.Fatalf("budget total %d pc %d shared %d, want %d %d %d", b.Total(), b.PageCacheBytes(), b.Shared(), total, pc, m.shared)
			}
			accts := make([]*memtrack.Account, testfw.IntBetween(r, 1, 6))
			for i := range accts {
				if accts[i], err = b.Account(fmt.Sprintf("battery-memory-%d", i)); err != nil {
					t.Fatal(err)
				}
			}
			m.used, m.refused = make([]int64, len(accts)), make([]uint64, len(accts))
			ops := testfw.AtLeast(r, 2000)
			for op := range ops {
				i := r.IntN(len(accts))
				if r.IntN(3) == 0 {
					n := r.Int64N(m.used[i]+2) + r.Int64N(2)
					if r.IntN(8) == 0 {
						n = m.used[i] + 1 + r.Int64N(64) // over-release
					}
					accts[i].Release(n)
					m.release(i, n)
				} else {
					free := m.shared - m.sum()
					if tracking {
						free = 1 << 20
					}
					n := drawAmount(r, free, max(m.shared, 1<<20))
					inUse := m.sum()
					want := m.reserve(i, n)
					err := accts[i].Reserve(n)
					switch {
					case want && err != nil:
						t.Fatalf("op %d: Reserve(%d) on account %d with %d of %d shared in use: %v, want success", op, n, i, inUse, m.shared, err)
					case !want && !errors.Is(err, memtrack.ErrPoolExhausted):
						t.Fatalf("op %d: Reserve(%d) on account %d with %d of %d shared in use: %v, want ErrPoolExhausted", op, n, i, inUse, m.shared, err)
					}
				}
				for j, a := range accts {
					if a.Used() != m.used[j] || a.Used() < 0 {
						t.Fatalf("op %d: account %d holds %d, model %d", op, j, a.Used(), m.used[j])
					}
					if a.Refused() != m.refused[j] {
						t.Fatalf("op %d: account %d refused %d, model %d", op, j, a.Refused(), m.refused[j])
					}
				}
				if s := m.sum(); b.MetadataUsed() != s || b.Pool().Used() != s || b.QueryUsed() != 0 {
					t.Fatalf("op %d: metadata %d, pool %d, query %d; model %d, 0", op, b.MetadataUsed(), b.Pool().Used(), b.QueryUsed(), s)
				}
			}
			n := 0
			for name, used := range b.Accounts() {
				if want := fmt.Sprintf("battery-memory-%d", n); name != want || used != m.used[n] {
					t.Fatalf("Accounts()[%d] = (%q, %d), want (%q, %d)", n, name, used, want, m.used[n])
				}
				n++
			}
			for i, a := range accts {
				a.Release(a.Used())
				if a.Used() != 0 {
					t.Fatalf("account %d holds %d after releasing everything", i, a.Used())
				}
			}
			if b.Pool().Used() != 0 {
				t.Fatalf("the pool holds %d after every account released", b.Pool().Used())
			}
			for _, bad := range []string{"", memtrack.ConsumerPageCache, memtrack.ConsumerQuery, "battery-memory-0"} {
				if _, err := b.Account(bad); err == nil {
					t.Fatalf("Account(%q) succeeded, want a refusal", bad)
				}
			}
			for i := len(accts); i < memtrack.MaxAccounts; i++ {
				if _, err := b.Account(fmt.Sprintf("battery-memory-%d", i)); err != nil {
					t.Fatalf("account %d of %d: %v", i, memtrack.MaxAccounts, err)
				}
			}
			if _, err := b.Account("battery-memory-over"); !errors.Is(err, memtrack.ErrPoolExhausted) {
				t.Fatalf("account %d: %v, want ErrPoolExhausted", memtrack.MaxAccounts+1, err)
			}
		}
	})
}

// TestAccountShared: at every published level up to eight goroutines, the
// goroutines reserve random amounts from one shared account and release them
// again. The account and the pool never hold more than the shared remainder
// or less than zero, the refusals the goroutines see equal the account's
// refusal count, and once every goroutine has released what it holds the
// account and the pool hold nothing.
func TestAccountShared(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	for _, level := range stress.Levels(env) {
		shared := int64(testfw.IntBetween(r, 1<<12, 1<<20))
		b, err := memtrack.NewBudget(shared, 0)
		if err != nil {
			t.Fatal(err)
		}
		a, err := b.Account("battery-memory-shared")
		if err != nil {
			t.Fatal(err)
		}
		var refused atomic.Uint64
		worker := func(_ context.Context, g *stress.Goroutine) error {
			var held int64
			defer func() { a.Release(held) }()
			for range g.Ops {
				if g.Stopped() {
					return nil
				}
				if held > 0 && g.Rand.IntN(3) == 0 {
					n := 1 + g.Rand.Int64N(held)
					a.Release(n)
					held -= n
				} else {
					n := 1 + g.Rand.Int64N(shared/4+1)
					if err := a.Reserve(n); err != nil {
						if !errors.Is(err, memtrack.ErrPoolExhausted) {
							return fmt.Errorf("Reserve(%d): %w", n, err)
						}
						refused.Add(1)
					} else {
						held += n
					}
				}
				if u, p := a.Used(), b.Pool().Used(); u < 0 || u > shared || p < 0 || p > shared {
					return fmt.Errorf("account %d, pool %d outside [0, %d]", u, p, shared)
				}
			}
			return nil
		}
		stress.Run(t, env, stress.Config{Workers: []stress.Worker{worker}, Ops: testfw.AtLeast(r, 20000), Levels: []int{level}})
		if a.Used() != 0 || b.Pool().Used() != 0 {
			t.Fatalf("level %d: account %d, pool %d after every goroutine released", level, a.Used(), b.Pool().Used())
		}
		if a.Refused() != refused.Load() {
			t.Fatalf("level %d: account refused %d, goroutines saw %d refusals", level, a.Refused(), refused.Load())
		}
	}
}

// TestStatementGrants: statements admitted against pools of random limits,
// with and without a per-statement limit, grow operator memory through a
// Local until the first refusal. A refusal is ErrStatementExceeded when what the
// statement asks for exceeds its own limit, whatever the pool has free, and
// ErrPoolExhausted when only the pool is short (memtrack.Stmt); the
// statement never holds more than its limit nor the pool more than its own;
// a Local below LocalSlack draws nothing; Finish returns the peak and the
// refusal and gives every byte back.
func TestStatementGrants(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ctx := ctxFor(t)
	for range testfw.AtLeast(r, 40) {
		limit := int64(testfw.IntBetween(r, int(8*memtrack.LocalSlack), 64<<20))
		stmtLimit := int64(0)
		if r.IntN(2) == 0 {
			stmtLimit = int64(testfw.IntBetween(r, int(8*memtrack.LocalSlack), 128<<20))
		}
		pool := memtrack.NewPool(limit)
		_, stmt, err := pool.Begin(ctx, 0, -1, stmtLimit)
		if err != nil {
			t.Fatalf("Begin: %v", err)
		}
		var loc memtrack.Local
		loc.Bind(stmt)
		if err := loc.Grow(memtrack.LocalSlack); err != nil || stmt.Used() != 0 {
			t.Fatalf("a Local at LocalSlack drew %d bytes (err %v)", stmt.Used(), err)
		}
		var refusal error
		for refusal == nil {
			refusal = loc.Grow(1 + r.Int64N(1<<20))
			if stmtLimit > 0 && stmt.Used() > stmtLimit {
				t.Fatalf("statement holds %d above its limit %d", stmt.Used(), stmtLimit)
			}
			if pool.Used() > limit {
				t.Fatalf("pool holds %d above its limit %d", pool.Used(), limit)
			}
		}
		// The Local is the only one, so the refused request would have made the
		// statement hold what the Local counts. One Grow can cross both limits.
		asked, wantErr := loc.Used(), memtrack.ErrPoolExhausted
		if stmtLimit > 0 && asked > stmtLimit {
			wantErr = memtrack.ErrStatementExceeded
		} else if asked <= limit {
			t.Fatalf("pool limit %d, statement limit %d: a request for %d bytes in all is refused: %v", limit, stmtLimit, asked, refusal)
		}
		if !errors.Is(refusal, wantErr) {
			t.Fatalf("pool limit %d, statement limit %d, %d bytes asked for: refusal %v, want %v", limit, stmtLimit, asked, refusal, wantErr)
		}
		if stmt.Refused() == nil {
			t.Fatalf("Stmt.Refused() = %v after refusal %v", stmt.Refused(), refusal)
		}
		loc.Close()
		peak, ref := stmt.Finish()
		// A first grant above the pool's limit is refused at a peak of zero.
		bound := limit
		if stmtLimit > 0 {
			bound = min(bound, stmtLimit)
		}
		if peak < 0 || peak > bound || ref == nil {
			t.Fatalf("Finish = (%d, %v), want a peak in [0, %d] and the refusal", peak, ref, bound)
		}
		if pool.Used() != 0 {
			t.Fatalf("pool holds %d after Finish", pool.Used())
		}
	}
}
