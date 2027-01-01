// Package checkpoint runs the paged engine's checkpointer ([Paged]): it
// writes back the dirty pages the WAL describes, makes them durable, and
// records a CHECKPOINT that moves the redo position forward, so the WAL a
// recovery replays stays bounded. It also owns the active-transaction table
// ([ATT]) a checkpoint record captures.
//
// # Concurrency
//
// [Paged] is safe for concurrent use: Trigger, TriggerCtx, RunOnce, Stop and
// Close may be called from any goroutine. [ATT] is safe for concurrent use
// through its sharded latches.
package checkpoint
