package distcentral

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/oracle"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// eachGraph calls check on at least rounds graphs of every domain, one subtest
// per domain: the first graph has maxN ids, the others fewer. check returns the
// number of answers it compared; a domain without any fails, because it proved
// nothing. The last input is printed when the subtest fails.
func eachGraph[W oracle.Weight](t *testing.T, domains []oracle.Domain, rounds, maxN int,
	check func(t *testing.T, env *testfw.Env, g *oracle.Graph[W]) int,
) {
	t.Helper()
	if len(domains) == 0 {
		t.Fatal("no domain")
	}
	for _, d := range domains {
		t.Run(string(d), func(t *testing.T) {
			env := testfw.Begin(t)
			var g *oracle.Graph[W]
			defer func() {
				if t.Failed() {
					t.Logf("last input: %v", g)
				}
			}()
			compared := 0
			for i := range testfw.AtLeast(env.Rand(), rounds) {
				n := maxN
				if i > 0 {
					n = testfw.IntBetween(env.Rand(), 2, maxN)
				}
				if d == oracle.DomainBigID {
					n = min(n, 12) // spread over up to 32 times as many ids
				}
				g = oracle.Generate[W](env.Rand(), d, oracle.Spec{N: n})
				compared += check(t, env, g)
				if t.Failed() {
					return
				}
			}
			if compared == 0 {
				t.Fatal("no answer was compared")
			}
			t.Logf("%d answers compared", compared)
		})
	}
}
