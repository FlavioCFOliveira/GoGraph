package sim

// sim_helpers_test.go holds the test helpers shared by several families. They
// lived in families sprint 382 task 3476 retired (snapshot, storage-fault,
// checkpoint-cadence and MVCC-substrate) and are kept here unchanged.

import (
	"fmt"
	"slices"
	"strings"
)

// storageFaultTestSeeds are a small fixed spread of seeds so the mechanical
// scenarios exercise several fixtures without depending on wall-clock timing.
var storageFaultTestSeeds = []uint64{0x1, 0xC5F11E00, 0x3A1C0FFA, 0xD125F00D, 0x109F0117, 0x9E3779B9}

// renderViolations formats violations one per line for a failure message.
func renderViolations(vs []Violation) string {
	var b strings.Builder
	for _, v := range vs {
		fmt.Fprintf(&b, "  [%s] %s: %s\n", v.Kind, v.Op, v.Message)
	}
	return b.String()
}

// violationsText joins violation messages for a test assertion.
func violationsText(vs []Violation) string {
	var b strings.Builder
	for i := range vs {
		b.WriteString(vs[i].Message)
		b.WriteByte('\n')
	}
	return b.String()
}

// equalInts reports whether a and b hold the same ints in the same order.
func equalInts(a, b []int) bool { return slices.Equal(a, b) }
