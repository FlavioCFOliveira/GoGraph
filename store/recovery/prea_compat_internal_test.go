package recovery

// prea_compat_internal_test.go — unit tests of the compatibility replay and the
// missing-slot policy of rmp #3138 (conditions C1 and C8 of
// docs/design-edge-property-dedup-2026-11.md).

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/adjlist"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// TestPreAFixture_LoneDelHasNoByHandleTwin pins that prea_wal_lonedel holds the
// case the design measured: a transaction whose only property frame is a
// per-pair OpDelEdgeProperty, with no OpDelEdgePropertyByHandle twin. Without it
// the differential test of that fixture would not cover the lone frame.
func TestPreAFixture_LoneDelHasNoByHandleTwin(t *testing.T) {
	t.Parallel()
	dir := copyFixture(t, "prea_wal_lonedel")
	var perPairDel, byHandleDel int
	lone := 0
	for _, p := range logPayloads(t, filepath.Join(dir, "wal")) {
		op, err := Decode(p)
		if err != nil {
			continue // a control record
		}
		switch op.Kind {
		case txn.OpDelEdgeProperty:
			perPairDel++
		case txn.OpDelEdgePropertyByHandle:
			byHandleDel++
		case txn.OpCommit:
			if perPairDel > 0 && byHandleDel == 0 {
				lone++
			}
			perPairDel, byHandleDel = 0, 0
		}
	}
	if lone == 0 {
		t.Fatal("prea_wal_lonedel holds no transaction with a per-pair OpDelEdgeProperty and no by-handle twin")
	}
}

// TestIsPreAStore pins the classification of a store as written before rmp
// #3138: a manifest older than version 6, or no manifest and a version-1 control
// file or a non-empty legacy single-file log; a current manifest, a version-2
// control file without a manifest, and an empty or absent legacy log are not.
func TestIsPreAStore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	walPath := filepath.Join(dir, "wal")
	v1 := wal.Control{Version: wal.ControlVersionLegacy}
	v2 := wal.Control{Version: wal.ControlVersion}
	fsys := osBackend{}
	cases := []struct {
		name            string
		haveManifest    bool
		manifestVersion int
		ctl             wal.Control
		segmented       bool
		legacyBytes     int
		want            bool
	}{
		{"manifest v5, control v2", true, 5, v2, true, 0, true},
		{"manifest v3, legacy log", true, 3, wal.Control{}, false, 10, true},
		{"manifest v6, control v1", true, 6, v1, true, 0, false},
		{"manifest v6, control v2", true, 6, v2, true, 0, false},
		{"no manifest, control v1", false, 0, v1, true, 0, true},
		{"no manifest, control v2", false, 0, v2, true, 0, false},
		{"no manifest, legacy log with frames", false, 0, wal.Control{}, false, 10, true},
		{"no manifest, empty legacy log", false, 0, wal.Control{}, false, -1, false},
		{"fresh directory", false, 0, wal.Control{}, false, 0, false},
	}
	for _, c := range cases {
		_ = os.Remove(walPath)
		switch {
		case c.legacyBytes > 0:
			if err := os.WriteFile(walPath, make([]byte, c.legacyBytes), 0o600); err != nil {
				t.Fatal(err)
			}
		case c.legacyBytes < 0:
			if err := os.WriteFile(walPath, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got := isPreAStore(fsys, walPath, c.haveManifest, c.manifestVersion, c.ctl, c.segmented); got != c.want {
			t.Errorf("%s: isPreAStore = %v, want %v", c.name, got, c.want)
		}
	}
	if !needsFormatFinish(true, snapshot.ManifestVersionSlotProps, v1, true) {
		t.Error("needsFormatFinish(manifest 6, control 1) = false, want true")
	}
	if needsFormatFinish(true, snapshot.ManifestVersionSlotProps, v2, true) || needsFormatFinish(true, 5, v1, true) {
		t.Error("needsFormatFinish is true for a store that is current or still pre-A")
	}
}

// TestCompatReplay_Bits pins the record bit: keyed by handle in a directed store
// (across page boundaries), by (source, handle) in a legacy undirected one, set
// and cleared independently.
func TestCompatReplay_Bits(t *testing.T) {
	t.Parallel()
	c := newCompatReplay(false, false)
	for _, h := range []uint64{1, 63, 64, compatPageBits - 1, compatPageBits, 3*compatPageBits + 7} {
		if c.has(9, h) {
			t.Fatalf("handle %d set before any set", h)
		}
		c.set(9, h)
		if !c.has(1, h) {
			t.Fatalf("handle %d not set (directed bits ignore the source)", h)
		}
	}
	c.clear(9, 64)
	if c.has(9, 64) || !c.has(9, 63) || !c.has(9, compatPageBits) {
		t.Fatal("clear of handle 64 changed another bit or left 64 set")
	}
	u := newCompatReplay(true, false)
	u.set(1, 101)
	if !u.has(1, 101) || u.has(2, 101) {
		t.Fatal("undirected bits must key by (source, handle): the two directions share a handle")
	}
	u.clear(1, 101)
	if u.has(1, 101) {
		t.Fatal("undirected clear left the bit set")
	}
}

// slotMissingCounter counts one metric name. metrics.SetBackend is
// process-wide, so the test that installs it is not parallel.
type slotMissingCounter struct {
	mu sync.Mutex
	n  map[string]uint64
}

func (s *slotMissingCounter) IncCounter(name string, d uint64) {
	s.mu.Lock()
	s.n[name] += d
	s.mu.Unlock()
}

// get reads the count of name under the lock: the vacuum goroutine of the
// graph the refused commits woke may still be incrementing counters.
func (s *slotMissingCounter) get(name string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n[name]
}

func (*slotMissingCounter) ObserveLatency(string, time.Duration) {}
func (*slotMissingCounter) SetGauge(string, float64)             {}

// TestReplay_ByHandleFrameWithoutSlot_IsCountedNoOp pins the missing-slot
// policy (condition C8): a committed OpSetEdgePropertyByHandle or
// OpDelEdgePropertyByHandle whose handle names no slot of its pair is replayed
// as a no-op, counted under store.recovery.applyOp.byHandleSlotMissing, and the
// handle high-water counter is still seeded past the handle the frame names.
//
// Such a frame can only come from a store written before rmp #3137 refused the
// live write with lpg.ErrEdgeHandleNotFound: that build kept by-handle
// properties in a bag keyed independently of the slot. This build refuses the
// commit instead, which the first half pins: the transaction carrying the write
// on a missing slot fails whole, with nothing logged and nothing applied, and
// the log replays clean. The frames are then applied directly through the
// replay apply, as a pre-A log presents them.
func TestReplay_ByHandleFrameWithoutSlot_IsCountedNoOp(t *testing.T) {
	cnt := &slotMissingCounter{n: map[string]uint64{}}
	metrics.SetBackend(cnt)
	defer metrics.SetBackend(nil)

	dir := t.TempDir()
	w, err := wal.Open(filepath.Join(dir, "wal"))
	if err != nil {
		t.Fatal(err)
	}
	g := lpg.New[string, int64](adjlist.Config{})
	s := txn.NewStoreWithOptions[string, int64](g, w, txn.Options[string, int64]{
		Codec: txn.NewStringCodec(), WeightCodec: txn.NewInt64WeightCodec(),
	})
	const h = 40
	tx := s.Begin()
	mustTx(t, tx.AddEdgeWithHandle("a", "b", 1, h))
	mustTx(t, tx.SetEdgePropertyByHandle("a", "b", h, "k", lpg.Int64Value(1)))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, missing := range []func(*txn.Tx[string, int64]) error{
		func(tx *txn.Tx[string, int64]) error {
			return tx.SetEdgePropertyByHandle("a", "b", h+7, "ghost", lpg.Int64Value(2)) // no slot carries h+7
		},
		func(tx *txn.Tx[string, int64]) error {
			return tx.DelEdgePropertyByHandle("a", "b", h+9, "k") // no slot carries h+9
		},
	} {
		tx = s.Begin()
		mustTx(t, tx.SetEdgePropertyByHandle("a", "b", h, "lost", lpg.Int64Value(9))) // a real slot, same transaction
		mustTx(t, missing(tx))
		if err := tx.Commit(); !errors.Is(err, lpg.ErrEdgeHandleNotFound) {
			t.Fatalf("Commit of a write on a missing slot = %v, want lpg.ErrEdgeHandleNotFound", err)
		}
	}
	if got := g.EdgePropertiesByHandle("a", "b", h); len(got) != 1 || got["k"] != lpg.Int64Value(1) {
		t.Fatalf("relationship %d = %v after the refused commits, want {k:1}", h, got)
	}
	tx = s.Begin()
	mustTx(t, tx.SetEdgePropertyByHandle("a", "b", h, "k2", lpg.Int64Value(3)))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	res, err := Open[string, int64](dir, legacyOpts())
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !res.IsClean() {
		t.Fatalf("recovery not clean: %v", res.TailErr)
	}
	if got := cnt.get("store.recovery.applyOp.byHandleSlotMissing"); got != 0 {
		t.Fatalf("byHandleSlotMissing = %d, want 0: a refused commit logs nothing", got)
	}
	got := res.Graph.EdgePropertiesByHandle("a", "b", h)
	if len(got) != 2 || got["k"] != lpg.Int64Value(1) || got["k2"] != lpg.Int64Value(3) {
		t.Fatalf("relationship %d = %v, want {k:1, k2:3}", h, got)
	}

	// The frames of a pre-A log, applied as replay applies them.
	codec := txn.NewStringCodec()
	frame := func(kind txn.OpKind, key string, val *lpg.PropertyValue, handle uint64) *Op {
		body, _ := codec.Encode(nil, "a")
		body, _ = codec.Encode(body, "b")
		body = binary.LittleEndian.AppendUint16(body, uint16(len(key)))
		body = append(body, key...)
		if val != nil {
			body = append(body, encodePropertyValueLike(*val)...)
		}
		body = binary.LittleEndian.AppendUint64(body, handle)
		return &Op{Kind: kind, Version: txn.OpRecordV3, Body: body}
	}
	ghost := lpg.Int64Value(2)
	if !applyOpCodec[string, int64](res.Graph, frame(txn.OpSetEdgePropertyByHandle, "ghost", &ghost, h+7), codec, nil, newTouchSet(), nil) {
		t.Fatal("a Set frame naming no slot was refused; it must be a counted no-op")
	}
	if got := cnt.get("store.recovery.applyOp.byHandleSlotMissing"); got != 1 {
		t.Fatalf("byHandleSlotMissing = %d after the Set frame, want 1", got)
	}
	if next := res.Graph.NextEdgeHandle(); next <= h+7 {
		t.Fatalf("NextEdgeHandle = %d, want > %d (a no-op frame still seeds the counter)", next, h+7)
	}
	if !applyOpCodec[string, int64](res.Graph, frame(txn.OpDelEdgePropertyByHandle, "k", nil, h+9), codec, nil, newTouchSet(), nil) {
		t.Fatal("a Del frame naming no slot was refused; it must be a counted no-op")
	}
	if got := cnt.get("store.recovery.applyOp.byHandleSlotMissing"); got != 2 {
		t.Fatalf("byHandleSlotMissing = %d after the Del frame, want 2", got)
	}
	if got := res.Graph.EdgePropertiesByHandle("a", "b", h); len(got) != 2 {
		t.Fatalf("relationship %d = %v after the no-op frames, want it unchanged", h, got)
	}
}
