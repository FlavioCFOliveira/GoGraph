package memtrack

import "testing"

// TestLocal_TryGrow: memory that the owner can do without is charged when there is room, and a
// refusal changes nothing: no charge, no refusal of the statement or of the pool.
func TestLocal_TryGrow(t *testing.T) {
	const limit = 10 * LocalSlack
	for _, tc := range []struct {
		name       string
		pool, stmt int64
	}{{"statement", 0, limit}, {"pool", limit, 0}} {
		p := NewPool(tc.pool)
		_, s := begin(t, p, 0, 0, tc.stmt)
		var l Local
		l.Bind(s)
		if l.StatementLimit() != tc.stmt {
			t.Errorf("%s: limit %d, want %d", tc.name, l.StatementLimit(), tc.stmt)
		}
		if !l.TryGrow(limit-1) || l.Used() != limit-1 || s.Used() != limit-1 {
			t.Errorf("%s: %d bytes used, %d granted", tc.name, l.Used(), s.Used())
		}
		if l.TryGrow(2) || l.Used() != limit-1 || s.Used() != limit-1 {
			t.Errorf("%s: a refused growth left %d bytes used, %d granted", tc.name, l.Used(), s.Used())
		}
		if s.Refused() != nil || p.Refused() != 0 {
			t.Errorf("%s: the refusal was recorded: %v, %d", tc.name, s.Refused(), p.Refused())
		}
		if err := l.Grow(2); err == nil || s.Refused() == nil {
			t.Errorf("%s: a growth that is needed was not refused", tc.name)
		}
		l.Close()
		if s.Used() != 0 {
			t.Errorf("%s: %d bytes left after Close", tc.name, s.Used())
		}
		s.Close()
	}
	var free Local
	if !free.TryGrow(1<<40) || free.StatementLimit() != 0 {
		t.Error("a Local without a statement refuses memory")
	}
}
