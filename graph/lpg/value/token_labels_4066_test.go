package value_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestCheckLabelCount: the refusal is typed and names the limit (rmp #4066).
func TestCheckLabelCount(t *testing.T) {
	testfw.Begin(t)
	for _, n := range []int{0, 1, 65_535} {
		if err := value.CheckLabelCount(n); err != nil {
			t.Errorf("%d labels: %v", n, err)
		}
	}
	err := value.CheckLabelCount(65_536)
	if !errors.Is(err, value.ErrTooManyLabels) || !strings.Contains(err.Error(), "65535") {
		t.Errorf("65,536 labels: %v, want ErrTooManyLabels with the limit", err)
	}
}
