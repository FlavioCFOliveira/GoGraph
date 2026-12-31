package recovery

import "context"

// WithKeptDeltaBytes returns a context under which a recovery keeps at most n bytes of count deltas
// before it reads the log a second time (rmp #4229).
func WithKeptDeltaBytes(ctx context.Context, n int64) context.Context {
	return context.WithValue(ctx, keptDeltasKey{}, n)
}
