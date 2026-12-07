package fixture

import (
	"math/rand"
	"testing"
)

// The file declares no benchmark, so it is not scanned.
func TestGlobal(t *testing.T) { _ = rand.Intn(10) }
