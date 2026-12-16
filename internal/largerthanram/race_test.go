//go:build race

package largerthanram

// raceEnabled reports a -race build: the memory bound is then not asserted,
// because the race detector's shadow memory lies outside the store's budget.
const raceEnabled = true
