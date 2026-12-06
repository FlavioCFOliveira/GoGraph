package recovery_test

// slot_props_crash_test.go — crash tests 4 and 5 of the storage section of
// docs/design-edge-property-dedup-2026-11.md (rmp #3138, condition C9), on
// stores this build writes: a relationship's properties are the cells of its
// adjacency slot and a Cypher relationship write logs one by-handle frame.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/recovery"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// slotStore is a durable Cypher store in dir: the recovered graph, its WAL
// writer and an engine over them.
type slotStore struct {
	g   *lpg.Graph[string, float64]
	w   *wal.Writer
	eng *cypher.Engine
}

// openSlotStore recovers dir and wraps it in a durable Cypher engine.
func openSlotStore(t *testing.T, dir string) *slotStore {
	t.Helper()
	res, err := recovery.Open[string, float64](dir, preaOpts())
	if err != nil {
		t.Fatalf("recovery.Open: %v", err)
	}
	w, err := wal.Open(filepath.Join(dir, "wal"))
	if err != nil {
		t.Fatal(err)
	}
	st := txn.NewStoreWithOptions[string, float64](res.Graph, w,
		txn.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()})
	return &slotStore{g: res.Graph, w: w, eng: cypher.NewEngineWithStore(st)}
}

// run executes each query as its own committed transaction.
func (s *slotStore) run(t *testing.T, queries ...string) {
	t.Helper()
	for _, q := range queries {
		r, err := s.eng.RunInTxAny(context.Background(), q, nil)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		for r.Next() {
		}
		if err := r.Err(); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		if err := r.Close(); err != nil {
			t.Fatalf("%s: close: %v", q, err)
		}
	}
}

// checkpoint publishes a snapshot of the store and folds the WAL under it.
func (s *slotStore) checkpoint(t *testing.T, dir string) {
	t.Helper()
	var mu sync.Mutex
	if err := checkpoint.New[string, float64](checkpoint.Config{Dir: dir}, s.g, s.w, &mu,
		checkpoint.WithMapperCodec[string, float64](txn.NewStringCodec())).RunCheckpoint(); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
}

// close makes the WAL durable and closes it.
func (s *slotStore) close(t *testing.T) {
	t.Helper()
	if err := s.w.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := s.w.Close(); err != nil {
		t.Fatal(err)
	}
}

// rows runs q and returns its rows rendered with preaCanon, sorted.
func rows(t *testing.T, eng *cypher.Engine, q string) []string {
	t.Helper()
	res, err := eng.Run(context.Background(), q, nil)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	cols := res.Columns()
	var out []string
	for res.Next() {
		rec := res.Record()
		parts := make([]string, len(cols))
		for i, c := range cols {
			parts[i] = preaCanon(rec[c])
		}
		out = append(out, strings.Join(parts, "|"))
	}
	if err := res.Err(); err != nil {
		t.Fatal(err)
	}
	_ = res.Close() // drained; an error was reported by Err
	sort.Strings(out)
	return out
}

// segmentFrame is one frame of the active segment with its byte range in the
// segment file.
type segmentFrame struct {
	op         recovery.Op
	start, end int64
}

// lastSegmentFrames returns the frames of the last segment of the WAL in dir,
// with their file offsets, and the segment file's path.
func lastSegmentFrames(t *testing.T, dir string) ([]segmentFrame, string) {
	t.Helper()
	segDir := wal.SegmentDir(filepath.Join(dir, "wal"))
	ents, err := os.ReadDir(segDir)
	if err != nil {
		t.Fatal(err)
	}
	// The last segment that holds a frame: the writer may already have
	// prepared an empty successor (a bare 32-byte header).
	var names []string
	for _, e := range ents {
		if fi, err := e.Info(); err == nil && strings.HasSuffix(e.Name(), ".wal") && fi.Size() > 32 {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		t.Fatal("no WAL segment holds a frame")
	}
	path := filepath.Join(segDir, names[len(names)-1])
	l, err := wal.OpenLog(filepath.Join(dir, "wal"))
	if err != nil {
		t.Fatal(err)
	}
	var all []wal.Frame
	for f := range l.Frames() {
		all = append(all, f)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// The frames of the last segment end at its file size; walk back from it.
	var out []segmentFrame
	end := fi.Size()
	for i := len(all) - 1; i >= 0 && end > 32; i-- {
		start := end - int64(wal.HeaderSizeV2) - int64(len(all[i].Payload))
		op, err := recovery.Decode(all[i].Payload)
		if err != nil || op.Version == wal.ControlRecordTag {
			op = recovery.Op{} // a control record, not a transaction op
		}
		out = append([]segmentFrame{{op: op, start: start, end: end}}, out...)
		end = start
	}
	if end != 32 {
		t.Fatalf("frames of %s do not tile it from its 32-byte header (first frame at %d)", path, end)
	}
	return out, path
}

// TestTornNinePropertyCreate_LeavesNothing is crash test 4: a Cypher CREATE of
// one relationship carrying nine properties logs one transaction (the
// relationship, then ONE OpSetEdgePropertiesByHandle frame carrying the nine
// properties since rmp #3154, then its OpCommit). A crash before that frame, a
// tail torn inside its header or its body, and a crash after the frame is
// durable but before the commit marker each leave a log whose last transaction
// has no marker: recovery must discard it whole, so neither the relationship nor
// any of its properties survives, and every earlier transaction does.
func TestTornNinePropertyCreate_LeavesNothing(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	s := openSlotStore(t, src)
	s.run(t,
		`CREATE (:N {k: 0}), (:N {k: 1})`,
		`MATCH (a:N {k: 0}), (b:N {k: 1}) CREATE (a)-[:S {rid: 1}]->(b)`,
		`MATCH (a:N {k: 0}), (b:N {k: 1}) CREATE (a)-[:T {p1: 1, p2: 2, p3: 3, p4: 4, p5: 5, p6: 6, p7: 7, p8: 8, p9: 9}]->(b)`,
	)
	s.close(t)

	frames, seg := lastSegmentFrames(t, src)
	// The last transaction: from the frame after the previous OpCommit to its own.
	last := len(frames) - 1
	for last >= 0 && frames[last].op.Kind != txn.OpCommit {
		last--
	}
	first := last - 1
	for first >= 0 && frames[first].op.Kind != txn.OpCommit {
		first--
	}
	first++
	var props []segmentFrame
	for _, f := range frames[first:last] {
		switch f.op.Kind {
		case txn.OpSetEdgePropertiesByHandle:
			props = append(props, f)
		case txn.OpSetEdgePropertyByHandle:
			t.Fatal("the CREATE logged a single by-handle property frame; this build logs its nine properties in one frame")
		case txn.OpSetEdgeProperty:
			t.Fatal("the CREATE logged a per-pair property frame; this build logs by-handle frames only")
		}
	}
	if len(props) != 1 {
		t.Fatalf("the CREATE transaction holds %d coalesced property frames, want 1", len(props))
	}
	pf := props[0]

	check := func(t *testing.T, cut int64, what string) {
		t.Helper()
		dir := t.TempDir()
		if err := os.CopyFS(dir, os.DirFS(src)); err != nil {
			t.Fatal(err)
		}
		segCopy := filepath.Join(wal.SegmentDir(filepath.Join(dir, "wal")), filepath.Base(seg))
		if err := os.Truncate(segCopy, cut); err != nil {
			t.Fatal(err)
		}
		res, err := recovery.Open[string, float64](dir, preaOpts())
		if err != nil {
			t.Fatalf("%s: Open: %v", what, err)
		}
		eng := cypher.NewEngine(res.Graph)
		if got := rows(t, eng, `MATCH ()-[r:T]->() RETURN count(r) AS n`); len(got) != 1 || got[0] != "0" {
			t.Fatalf("%s: the torn CREATE's relationship survived: %v", what, got)
		}
		for i := 1; i <= 9; i++ {
			if got := rows(t, eng, fmt.Sprintf(`MATCH ()-[r]->() WHERE r.p%d IS NOT NULL RETURN count(r) AS n`, i)); got[0] != "0" {
				t.Fatalf("%s: property p%d of the torn CREATE survived", what, i)
			}
		}
		if got := rows(t, eng, `MATCH (:N {k: 0})-[r:S]->(:N {k: 1}) RETURN properties(r) AS p`); len(got) != 1 || got[0] != "{rid: 1}" {
			t.Fatalf("%s: the committed relationship before the CREATE = %v, want [{rid: 1}]", what, got)
		}
	}
	check(t, pf.start, "before the property frame")
	check(t, pf.start+int64(wal.HeaderSizeV2)/2, "tail torn inside the property frame's header")
	check(t, pf.start+(pf.end-pf.start)/2, "tail torn inside the property frame's body")
	check(t, pf.end-1, "property frame one byte short")
	check(t, pf.end, "property frame durable, commit marker lost")

	// The complete log recovers the relationship and its nine properties.
	res, err := recovery.Open[string, float64](src, preaOpts())
	if err != nil {
		t.Fatal(err)
	}
	if got := rows(t, cypher.NewEngine(res.Graph), `MATCH ()-[r:T]->() RETURN properties(r) AS p`); len(got) != 1 ||
		got[0] != "{p1: 1, p2: 2, p3: 3, p4: 4, p5: 5, p6: 6, p7: 7, p8: 8, p9: 9}" {
		t.Fatalf("complete log: %v", got)
	}
}

// TestSlotPropsSnapshotThenLowerSiblingDelete is crash test 5: a version-6
// snapshot of a hub whose 40 parallel relationships (past the handle-index
// threshold) carry their own properties, then a WAL suffix that writes by
// handle, deletes the LOWEST sibling (every later slot shifts down by one), and
// writes by handle again. After recovery every relationship must still carry
// exactly its own properties (R2: a property stays on its handle, whatever slot
// it moved to), read through Cypher and through the by-handle read, which on
// this entry goes through the handle-to-slot index rebuilt after the shift.
func TestSlotPropsSnapshotThenLowerSiblingDelete(t *testing.T) {
	t.Parallel()
	const n = 40
	dir := t.TempDir()
	s := openSlotStore(t, dir)
	s.run(t, `CREATE (:N {k: 0}), (:N {k: 1})`)
	want := map[int]string{}
	for i := 1; i <= n; i++ {
		s.run(t, fmt.Sprintf(`MATCH (a:N {k: 0}), (b:N {k: 1}) CREATE (a)-[:T {rid: %d, v: %d}]->(b)`, i, i*10))
		want[i] = fmt.Sprintf("{rid: %d, v: %d}", i, i*10)
	}
	s.checkpoint(t, dir)
	m, err := snapshot.ReadManifestFile(filepath.Join(dir, "snapshot", "manifest.json"))
	if err != nil || m.Version != snapshot.ManifestVersionSlotProps {
		t.Fatalf("checkpoint manifest version %d (err %v), want %d", m.Version, err, snapshot.ManifestVersionSlotProps)
	}
	s.run(t,
		`MATCH ()-[r:T]->() WHERE r.rid = 35 SET r.w = 1`,
		`MATCH ()-[r:T]->() WHERE r.rid = 1 DELETE r`,
		`MATCH ()-[r:T]->() WHERE r.rid = 36 SET r.x = 2`,
		`MATCH ()-[r:T]->() WHERE r.rid = 2 REMOVE r.v`,
	)
	delete(want, 1)
	want[35] = "{rid: 35, v: 350, w: 1}"
	want[36] = "{rid: 36, v: 360, x: 2}"
	want[2] = "{rid: 2}"
	s.close(t)

	res, err := recovery.Open[string, float64](dir, preaOpts())
	if err != nil {
		t.Fatal(err)
	}
	got := rows(t, cypher.NewEngine(res.Graph), `MATCH ()-[r:T]->() RETURN r.rid AS rid, properties(r) AS p`)
	wantRows := make([]string, 0, len(want))
	for rid, p := range want {
		wantRows = append(wantRows, fmt.Sprintf("%d|%s", rid, p))
	}
	sort.Strings(wantRows)
	if strings.Join(got, "\n") != strings.Join(wantRows, "\n") {
		t.Fatalf("recovered relationships differ:\n got  %v\n want %v", got, wantRows)
	}
	// The by-handle read on the 39-slot entry (index path) agrees with Cypher.
	srcKey, dstKey := nodeKeyByK(t, res.Graph, 0), nodeKeyByK(t, res.Graph, 1)
	handles := res.Graph.AppendEdgeHandles(srcKey, dstKey, nil)
	if len(handles) != n-1 {
		t.Fatalf("hub carries %d relationships, want %d", len(handles), n-1)
	}
	for _, h := range handles {
		props := res.Graph.EdgePropertiesByHandle(srcKey, dstKey, h)
		rid, ok := props["rid"].Int64()
		if !ok {
			t.Fatalf("relationship %d has no rid: %v", h, props)
		}
		w := want[int(rid)]
		keys := make([]string, 0, len(props))
		for k := range props {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			v, _ := props[k].Int64()
			parts[i] = fmt.Sprintf("%s: %d", k, v)
		}
		if g := "{" + strings.Join(parts, ", ") + "}"; g != w {
			t.Fatalf("by-handle read of relationship %d (rid %d) = %s, want %s", h, rid, g, w)
		}
	}
}

// nodeKeyByK returns the natural key of the node whose property k is v.
func nodeKeyByK(t *testing.T, g *lpg.Graph[string, float64], v int64) string {
	t.Helper()
	var key string
	g.AdjList().Mapper().Walk(func(_ graph.NodeID, n string) bool {
		if p, ok := g.GetNodeProperty(n, "k"); ok {
			if x, _ := p.Int64(); x == v {
				key = n
			}
		}
		return true
	})
	if key == "" {
		t.Fatalf("no node with k=%d", v)
	}
	return key
}
