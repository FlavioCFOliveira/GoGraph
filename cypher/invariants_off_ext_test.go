//go:build !gograph_invariants

package cypher_test

import "testing"

// skipAllocationGate lets an allocation gate run; see invariants_on_ext_test.go.
func skipAllocationGate(*testing.T) {}
