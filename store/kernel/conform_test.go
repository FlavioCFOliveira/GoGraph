package kernel_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/kernelconf"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/storetest"
)

// TestConformance runs the kernelconf cursor suite over the paged store's
// kernel, on a storetest store (random backend, engine options and epilogue
// crash), with its reference model where the suite asks for it. Run it with and without the
// gograph_invariants build tag: the misuse rows check the cursor state
// machine under the tag and the documented answers without it.
func TestConformance(t *testing.T) {
	testfw.Begin(t)
	kernelconf.Run(t, func(t *testing.T, env *testfw.Env, opts ...storetest.Option) *kernelconf.Store {
		return storetest.Open[string, int64](t, env, opts...)
	})
}
