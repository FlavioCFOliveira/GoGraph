package metrics

import "context"

// quietKey marks the context of [Quiet].
type quietKey struct{}

// Quiet returns a context under which [IncCounterContext] and [SetGaugeContext] do
// nothing. check.Verify runs the recovery of a store in memory under it: what that
// recovery finds is no event of the process and no state of a store it has open.
func Quiet(ctx context.Context) context.Context { return context.WithValue(ctx, quietKey{}, true) }

// IncCounterContext is [IncCounter], unless ctx comes from [Quiet]. It is for events of
// an open and of background passes, not for hot paths: it looks a value up in ctx.
func IncCounterContext(ctx context.Context, name string, delta uint64) {
	if ctx.Value(quietKey{}) == nil {
		IncCounter(name, delta)
	}
}

// SetGaugeContext is to [SetGauge] what [IncCounterContext] is to [IncCounter].
func SetGaugeContext(ctx context.Context, name string, v float64) {
	if ctx.Value(quietKey{}) == nil {
		SetGauge(name, v)
	}
}
