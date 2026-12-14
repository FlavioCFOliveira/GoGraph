package main

// ladder_test.go — the short-layer gate of phase 6, the concurrency ladder
// (rmp #2934): every arm at 1, 8 and 64 goroutines.
//
// Layer: short. The soak layer (ladder_soak_test.go) runs 256 and 1024.

import (
	"bytes"
	"context"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
)

// samplerKeys are the frontier and growth counters every sampled arm emits.
var samplerKeys = []string{
	"peak_in_flight_commits", "peak_sessions_waiting", "out_of_order_publications",
	"helped_publications", "max_visibility_lag", "peak_versions_total",
	"peak_unregistered_snapshots", "watermark_regressions", "horizon_stale_leaves",
	"snapshot_capacity", "conflicts_by_store", "in_flight_commits_end",
	"quiesced_versions_total",
}

// txKeys are the operation counters every writer arm emits.
var txKeys = []string{"commits_per_sec", "refused_attempts", "longest_retry_streak", "longest_retry_streak_time", "unrecovered"}

// requiredKeys lists every counter a complete ladder run must have printed.
func requiredKeys(lc *ladderConfig) []string {
	sampled := []string{"L01", "L04.sessionless", "L04.session", "L05", "L06", "L08",
		"L10.sessionless", "L10.session", "L11.sessionless", "L11.session",
		"L13", "MG11", "L14", "L15", "L18", "L19", "IX11", "L21"}
	writers := []string{"L01", "L04.sessionless", "L04.session", "L05", "L06", "L08",
		"L10.sessionless", "L10.session", "L11.sessionless", "L11.session", "L15", "L18", "L19", "L22"}
	var keys []string
	for _, r := range sampled {
		for _, k := range samplerKeys {
			keys = append(keys, r+"."+k)
		}
	}
	for _, r := range writers {
		for _, k := range txKeys {
			keys = append(keys, r+"."+k)
		}
	}
	for _, r := range []string{"L10.sessionless", "L10.session", "L11.sessionless", "L11.session"} {
		keys = append(keys, r+".self_conflicts", r+".longest_self_conflict_streak", r+".longest_self_conflict_streak_time")
	}
	keys = append(keys,
		"L01.forbidden", "L01.permitted_g2_item", "L02.write_skew_permitted", "L03.repeatable_reads",
		"L05.large_longest_refused_streak", "L06.seek_scan_mismatches", "L06.seek_scan_first_mismatches", "L06.seek_equals_scan", "L06.btree_index_equals_scan", "L06.noop_set_over_peer_committed", "L06.btree_value_mismatches", "L07.own_seek_equals_scan",
		"L08.undo_bytes_held", "L08.retention_shown", "L10.sessionless.store_bytes_after",
		"L10.sessionless.commit_p99_during_checkpoint", "L13.duplicates", "L13.failed_callers", "L14.duplicates",
		"L15.dangling_arcs", "L15.stale_detach_refused", "L16.traversal_repeatable", "L16.young_node_stays_invisible", "L17.cancel_return_lag", "L18.dangling_arcs",
		"L19.ddl_max_latency", "mem.heap_alloc_bytes",
		"IX11.seeks_planned_as_index", "IX11.commits_overlapped_reads", "IX11.never_mixed", "IX11.seek_equals_scan",
		"L21.reclaimed_during_reads", "L21.node_seen_exactly_once", "L21.value_committed_by_start", "L21.repeatable",
		"L22.checkpoints_ran", "L22.snapshot_total_and_count_constant", "L22.crash_image_after_checkpoint",
		"L22.crash.snapshot_used", "L22.crash.total_and_count_unchanged", "L22.crash.acked_present")
	if lc.soak {
		keys = append(keys, "L09.unregistered_snapshots", "L09.past_capacity_unregistered",
			"L10.sessionless.self_streak_below_budget", "L11.sessionless.self_streak_below_budget")
	}
	return keys
}

// runLadder runs the ladder and holds it to every check and every counter.
func runLadder(t *testing.T, lc *ladderConfig) {
	t.Helper()
	var buf bytes.Buffer
	out, err := phaseLadder(context.Background(), &buf, lc)
	if err != nil {
		t.Fatalf("ladder: %v\n%s", err, buf.String())
	}
	for _, f := range out.failed() {
		t.Error(f)
	}
	if len(lc.rows) == 0 {
		for _, k := range requiredKeys(lc) {
			if !out.has(k) {
				t.Errorf("the ladder never emitted %s", k)
			}
		}
	}
	if t.Failed() || testing.Verbose() {
		t.Log("\n" + buf.String())
	}
}

// ladderSoloOps is the per-arm total at level 1 in the short layer (rmp #3159).
// One goroutine has no peer to contend with, so level 1 proves only that every
// arm's checks hold on an uncontended run; each operation there is a serial
// commit paying a full injected fsync, which made level 1 the slowest level.
// At 8 every level-1 check evaluates on observed work (L01 3 read
// transactions, L06 an own-write seek, L10 commits overlapping checkpoints);
// 4, the per-goroutine floor, also passes but leaves L01 one read transaction.
// Arms in rowOps keep their measured totals (forRow overrides this).
const ladderSoloOps = 8

// TestLadder is the short layer: 1, 8 and 64 goroutines.
//
// Level 1 runs every per-level arm at ladderSoloOps operations; levels 8 and 64
// run the default totals, the once-per-run arms at 64, and the check that every
// counter was emitted. The durable stores run with injected fsync latency
// (internal/synclatency, rmp #3022), so the commit window a RAM drive shrinks
// stays open.
func TestLadder(t *testing.T) {
	lat := synclatency.ForTest(t)

	solo := defaultLadderConfig()
	solo.levels = []int{1}
	solo.totalOps = ladderSoloOps
	solo.syncLatency = lat
	for _, r := range ladderRows() {
		if !r.once {
			solo.rows = append(solo.rows, r.id)
		}
	}
	runLadder(t, &solo)

	lc := defaultLadderConfig()
	lc.levels = []int{8, 64}
	lc.syncLatency = lat
	runLadder(t, &lc)
}

// TestLadderL22ImageFollowsCheckpoint guards L22's crash-image trigger (rmp
// #3162). The hook starts the checkpointer only once the image is claimed, the
// worst case of the race a loaded host produces: the first checkpoint has not
// finished at the half-way acknowledgement. The old trigger required a
// completed checkpoint before claiming, so under the hook it never claimed and
// crash_image_after_checkpoint failed on every run; the image must now be
// taken, after a checkpoint, and recover every acknowledged transfer.
func TestLadderL22ImageFollowsCheckpoint(t *testing.T) {
	lc := defaultLadderConfig()
	lc.levels = []int{8}
	lc.rows = []string{"L22"}
	lc.syncLatency = synclatency.ForTest(t)
	lc.holdFirstCheckpoint = true
	runLadder(t, &lc)
}
