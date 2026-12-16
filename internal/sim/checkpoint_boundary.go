package sim

import "fmt"

// checkpoint_boundary.go forces a run across the CHECKPOINT boundary of the
// paged engine and proves where the recovered state came from (sprint 382
// task 3476; it replaces the snapshot-boundary crossing of the retired
// snapshot engine).
//
// A scenario that writes values and reads them back after a crash proves
// nothing about the data files if recovery could have rebuilt every value from
// the write-ahead log. [crossCheckpointBoundaryOn] checkpoints the store (every
// dirty page flushed and fsynced, the redo position moved past every committed
// write), takes a host crash and reopens; [checkCheckpointSourcedRecovery] then
// requires that recovery found the checkpoint and redid no committed
// transaction, so every value the checkers read back afterwards was decoded
// from the data files. Redo may still apply op blocks of the engine's own
// background maintenance logged after the checkpoint (purge and page
// reclamation write pages asynchronously); those belong to no user
// transaction, and are counted, not refused.

// checkpointBoundary is the measured evidence of one forced crossing.
type checkpointBoundary struct {
	// label names the crossing in a violation message.
	label string
	// crossed distinguishes a real crossing from the zero value.
	crossed bool
	// recovered records that the reopen ran a recovery (the WAL held frames).
	recovered bool
	// checkpointFound is the recovery's own report that it started at a
	// checkpoint record.
	checkpointFound bool
	// records, commits, applied and images are the recovery's scan counters:
	// records scanned from the redo position, COMMIT records among them, op
	// blocks applied and full-page images installed.
	records, commits, applied, images uint64
}

// summary renders the measured numbers for a test log or a failure message.
func (b checkpointBoundary) summary() string {
	return fmt.Sprintf("recovered=%t checkpoint found=%t, %d records scanned, %d commits redone, %d op blocks applied, %d page images installed",
		b.recovered, b.checkpointFound, b.records, b.commits, b.applied, b.images)
}

// crossCheckpointBoundary forces the simulator's store across the checkpoint
// boundary and records the measurements in [Simulator.boundary]. The crossing
// counts towards the run's crash and checkpoint statistics. It returns an
// error — never a violation — when the simulator has no durable store.
func (s *Simulator) crossCheckpointBoundary(label string) error {
	if s.store == nil {
		return fmt.Errorf("sim: %s: no durable store to checkpoint"+
			" (the scenario enabled neither crashes, a disk budget, nor checkpointing)", label)
	}
	store, b, err := crossCheckpointBoundaryOn(s.store, label)
	if err != nil {
		return err
	}
	s.store = store
	s.engine = NewEngineAdapter(store.Engine())
	s.checkpointCount++
	s.crashCount++
	s.replayedOps += store.WALOps()
	s.boundary = b
	return nil
}

// crossCheckpointBoundaryOn checkpoints st, crashes its host and reopens it,
// returning the replacement store and the measurements. st must not be used
// afterwards.
func crossCheckpointBoundaryOn(st *SimStore, label string) (*SimStore, checkpointBoundary, error) {
	b := checkpointBoundary{label: label, crossed: true}
	if err := st.Checkpoint(); err != nil {
		return nil, b, fmt.Errorf("sim: %s: checkpoint: %w", label, err)
	}
	disk, cfg := st.disk, st.Config()
	st.CrashHost()
	store, err := OpenSimStore(disk, cfg)
	if err != nil {
		return nil, b, fmt.Errorf("sim: %s: recovery reopen: %w", label, err)
	}
	if out := store.Recovery(); out != nil {
		b.recovered = true
		b.checkpointFound = out.CheckpointFound
		b.records, b.commits = out.Stats.Records, out.Stats.Commits
		b.applied, b.images = out.Stats.Applied, out.Stats.Images
	}
	return store, b, nil
}

// checkCheckpointSourcedRecovery adjudicates that a forced crossing put the
// data files — and nothing else — between the writes and the read-back:
//
//   - no crossing at all: every read-back could have been served by redo;
//   - no recovery or no checkpoint record found: the reopen did not start at
//     the checkpoint the crossing took;
//   - a committed transaction redone: redo rebuilt part of the user state, so
//     a surviving value is not evidence the data files held it.
func checkCheckpointSourcedRecovery(tick int64, b checkpointBoundary) []Violation {
	const op = "checkpoint-sourced recovery"
	fail := func(format string, args ...any) []Violation {
		return []Violation{{
			Kind: ViolationACIDDurability, Tick: tick, Op: op,
			Message: b.label + ": " + fmt.Sprintf(format, args...) + " (" + b.summary() + ")",
		}}
	}
	switch {
	case !b.crossed:
		return fail("the run never crossed the checkpoint boundary: every read-back could have been served by redo")
	case !b.recovered || !b.checkpointFound:
		return fail("the reopen did not recover from the checkpoint the crossing took")
	case b.commits != 0:
		return fail("redo redid committed transactions after the checkpoint: the recovered graph did not come from the data files alone")
	}
	return nil
}
