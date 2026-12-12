//go:build gograph_crashinject

package crashinject_test

// paged_test.go — the crash battery of the disk-primary (paged) engine, sprint
// 382 task 3480.
//
// Each scenario runs a cmd/crashinject-helper workload on a paged store
// (store.OpenPaged, store/bulk.Build or internal/migrate.Migrate) and kills it
// with SIGKILL at one crashpoint of the engine: a data-file page write-back
// (whole, and torn so that only the page's full-page image can restore it),
// the four steps of the fuzzy checkpoint, the WAL segment rollover, fsync and
// reclaim, a rollback step (CLR), a purge step, the bulk build and the
// migration. The parent then recovers the directory in-process with
// store.OpenPaged and holds it to the helper's oracle (see paged.go in the
// helper):
//
//   - durability: every acknowledged group is present, every acknowledged
//     deletion absent;
//   - atomicity: every group present is present in full — three nodes with
//     their label and properties, two relationships with their type and
//     property — and nothing outside the attempted groups exists;
//   - losers: no group written by a transaction that never committed survives;
//   - consistency: the count store agrees with a scan, freshly allocated node
//     ids are unique (purge never releases an id twice), and the store
//     checkpoints, closes and reopens to the same content.
//
// Compiled only with the gograph_crashinject tag (crashpoints are no-ops
// otherwise):
//
//	go test -tags gograph_crashinject -run TestPaged ./internal/crashinject/

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/crashinject"
	"github.com/FlavioCFOliveira/GoGraph/internal/migrate"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/checkpoint"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/undo"
)

// Helper protocol constants, mirrored from cmd/crashinject-helper/paged.go so a
// change on either side is reconciled deliberately.
const (
	pagedWorkloadEnv   = "GOGRAPH_CRASH_WORKLOAD"
	pagedStoreSub      = "store"
	pagedPointWritten  = "paged.writeback.written"
	pagedPointTorn     = "paged.writeback.torn"
	pagedPointLoser    = "paged.helper.loser-open"
	pagedChildTimeout  = 90 * time.Second
	pagedFreshNodes    = 400
	pagedMinCacheBytes = "1048576" // the smallest page cache Options.Validate accepts, so eviction writes back
)

// pagedOracle is what the helper announced before it died.
type pagedOracle struct {
	tried, acked, delTried, delAcked, losers map[int64]bool
	torn                                     []tornWrite
	pad                                      int
}

type tornWrite struct {
	path string
	off  int64
}

func newPagedOracle(pad int) *pagedOracle {
	return &pagedOracle{
		tried: map[int64]bool{}, acked: map[int64]bool{}, delTried: map[int64]bool{},
		delAcked: map[int64]bool{}, losers: map[int64]bool{}, pad: pad,
	}
}

// parse adds the oracle lines of stdout.
func (o *pagedOracle) parse(t *testing.T, stdout []byte) {
	t.Helper()
	sc := bufio.NewScanner(bytes.NewReader(stdout))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) == 0 {
			continue
		}
		if f[0] == "TORN" && len(f) == 3 {
			off, err := strconv.ParseInt(f[2], 10, 64)
			if err != nil {
				t.Fatalf("oracle line %q: %v", sc.Text(), err)
			}
			o.torn = append(o.torn, tornWrite{path: f[1], off: off})
			continue
		}
		set := map[string]map[int64]bool{"TRY": o.tried, "ACK": o.acked, "DTRY": o.delTried, "DACK": o.delAcked, "LOSER": o.losers}[f[0]]
		if set == nil || len(f) != 2 {
			continue // diagnostic output
		}
		id, err := strconv.ParseInt(f[1], 10, 64)
		if err != nil {
			t.Fatalf("oracle line %q: %v", sc.Text(), err)
		}
		set[id] = true
	}
}

// pagedRun is one helper invocation.
type pagedRun struct {
	workload, point string
	after           int
	env             []string
	timeout         time.Duration
}

// runPagedChild runs r on dir, requires a crashpoint kill, and adds the
// child's announcements to o.
func runPagedChild(t *testing.T, dir string, r pagedRun, o *pagedOracle, seed uint64) {
	t.Helper()
	env := append([]string{
		pagedWorkloadEnv + "=" + r.workload,
		"GOGRAPH_CRASH_AFTER=" + strconv.Itoa(r.after),
		synclatency.EnvSeed + "=" + strconv.FormatUint(seed, 10),
		"GOGRAPH_PAGED_PAD=" + strconv.Itoa(o.pad),
	}, r.env...)
	timeout := r.timeout
	if timeout == 0 {
		timeout = pagedChildTimeout
	}
	out, err := crashinject.Run(t, r.point, crashinject.Opts{Dir: dir, Env: env, Timeout: timeout})
	if err != nil {
		t.Fatalf("Run(%s, %s): %v", r.workload, r.point, err)
	}
	o.parse(t, out.Stdout)
	if !out.Killed {
		t.Fatalf("helper %s was not killed at %s (after %d hits): exit %d, timed out %v, signal %v\nstdout tail: %s\nstderr: %s",
			r.workload, r.point, r.after, out.ExitCode, out.TimedOut, out.Signal, tail(out.Stdout, 400), out.Stderr)
	}
}

func tail(b []byte, n int) []byte {
	if len(b) > n {
		return b[len(b)-n:]
	}
	return b
}

// pagedOpts are the options the parent recovers with: the store defaults
// (which also select the bounded page cache) and the built-in checkpoint
// triggers out of reach.
func pagedOpts() (store.Options[string, float64], *paged.Options) {
	return store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()},
		&paged.Options{PageCacheBytes: 8 << 20, CheckpointInterval: 1 << 40, CheckpointWALBytes: 1 << 40}
}

func openPagedStore(t *testing.T, dir string) *store.Opened[string, float64] {
	t.Helper()
	opts, popts := pagedOpts()
	popts.SyncLatency = synclatency.ForTest(t)
	o, err := store.OpenPaged(dir, opts, popts)
	if err != nil {
		t.Fatalf("recover %s: %v", dir, err)
	}
	return o
}

func closePagedStore(t *testing.T, o *store.Opened[string, float64]) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := o.CloseCtx(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// awaitLosers waits for the restart rollback of every loser recovery queued.
func awaitLosers(t *testing.T, g *paged.Graph[string, float64]) {
	t.Helper()
	c := g.Components()
	if c.Recovery == nil {
		return
	}
	deadline := time.Now().Add(30 * time.Second)
	for _, e := range c.Recovery.Losers {
		for {
			st, _ := c.Status.Resolve(e.TxID)
			if st == mvcc.StatusAborted || st == mvcc.StatusAbsent {
				break
			}
			if err := c.Rollback.Err(); err != nil {
				t.Fatalf("restart rollback failed: %v", err)
			}
			if time.Now().After(deadline) {
				t.Fatalf("restart rollback of %#x not finished: status %v", e.TxID, st)
			}
			time.Sleep(time.Millisecond)
		}
	}
}

// awaitPurge waits until purge has no ended transaction left to purge, so a
// re-walk of an interrupted purge has finished before ids are allocated.
func awaitPurge(t *testing.T, g *paged.Graph[string, float64]) {
	t.Helper()
	p := g.Components().Purger
	deadline := time.Now().Add(30 * time.Second)
	for {
		p.Notify()
		if err := p.Err(); err != nil {
			t.Fatalf("purge failed: %v", err)
		}
		if s := p.Stats(); s.History == 0 && s.Passes > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("purge did not settle: %+v", p.Stats())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// pagedNode and pagedRel are the content of one recovered record.
type pagedNode struct {
	id     uint64
	key    string
	labels []string
	props  map[string]lpg.PropertyValue
}

type pagedRel struct {
	src, dst string
	typ      string
	props    map[string]lpg.PropertyValue
}

// dumpPaged reads every node and relationship visible to a new transaction.
func dumpPaged(t *testing.T, g *paged.Graph[string, float64]) ([]pagedNode, []pagedRel) {
	t.Helper()
	ctx := t.Context()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // read-only transaction
	snap := tx.Snapshot()
	k := g.Kernel()
	resolve := func(kind record.TokenKind, id uint32) string {
		name, ok, err := g.Tokens().Resolve(ctx, kind, id)
		if err != nil || !ok {
			t.Fatalf("resolve token %v %d: %v (found %v)", kind, id, err, ok)
		}
		return name
	}
	keys := map[uint64]string{}
	keyOf := func(id uint64) string {
		if key, ok := keys[id]; ok {
			return key
		}
		key, ok, err := tx.NodeKey(ctx, id)
		if err != nil || !ok {
			t.Fatalf("key of node %d: %v (found %v)", id, err, ok)
		}
		keys[id] = key
		return key
	}
	pc := k.PropertyCursor()
	defer pc.Close()
	readProps := func() map[string]lpg.PropertyValue {
		props := map[string]lpg.PropertyValue{}
		for pc.Next() {
			v, err := pc.Value()
			if err != nil {
				t.Fatalf("property value: %v", err)
			}
			props[resolve(record.TokenPropKey, pc.Key())] = v
		}
		if err := pc.Err(); err != nil {
			t.Fatalf("property cursor: %v", err)
		}
		return props
	}
	var nodes []pagedNode
	nc := k.NodeCursor()
	defer nc.Close()
	nc.Scan(ctx, snap, 0, 0)
	for nc.Next() {
		ids, err := nc.Labels(nil)
		if err != nil {
			t.Fatalf("labels of node %d: %v", nc.ID(), err)
		}
		n := pagedNode{id: nc.ID(), key: keyOf(nc.ID())}
		for _, id := range ids {
			n.labels = append(n.labels, resolve(record.TokenLabel, id))
		}
		slices.Sort(n.labels)
		if err := nc.Properties(pc); err != nil {
			t.Fatalf("properties of node %d: %v", nc.ID(), err)
		}
		n.props = readProps()
		nodes = append(nodes, n)
	}
	if err := nc.Err(); err != nil {
		t.Fatalf("node scan: %v", err)
	}
	var rels []pagedRel
	rc := k.RelCursor()
	defer rc.Close()
	rc.Scan(ctx, snap, 0, 0)
	for rc.Next() {
		r := pagedRel{src: keyOf(rc.Source()), dst: keyOf(rc.Target()), typ: resolve(record.TokenRelType, rc.Type())}
		if err := rc.Properties(pc); err != nil {
			t.Fatalf("properties of relationship %d: %v", rc.ID(), err)
		}
		r.props = readProps()
		rels = append(rels, r)
	}
	if err := rc.Err(); err != nil {
		t.Fatalf("relationship scan: %v", err)
	}
	return nodes, rels
}

// pagedPad mirrors the helper's pad property.
func pagedPad(id int64, j, n int) string {
	if n == 0 {
		return ""
	}
	seed := fmt.Sprintf("%d.%d|", id, j)
	return strings.Repeat(seed, n/len(seed)+1)[:n]
}

// parseKey splits "k<id>-<j>".
func parseKey(key string) (id int64, j int, ok bool) {
	s, found := strings.CutPrefix(key, "k")
	if !found {
		return 0, 0, false
	}
	a, b, found := strings.Cut(s, "-")
	if !found {
		return 0, 0, false
	}
	id, err1 := strconv.ParseInt(a, 10, 64)
	jj, err2 := strconv.Atoi(b)
	return id, jj, err1 == nil && err2 == nil && jj >= 0 && jj < 3
}

// checkPaged holds the recovered graph to the oracle and returns the number of
// groups present. Every violation is reported.
func checkPaged(t *testing.T, g *paged.Graph[string, float64], o *pagedOracle) int {
	t.Helper()
	nodes, rels := dumpPaged(t, g)
	type group struct {
		nodes [3]bool
		rels  int
	}
	groups := map[int64]*group{}
	get := func(id int64) *group {
		if groups[id] == nil {
			groups[id] = &group{}
		}
		return groups[id]
	}
	for _, n := range nodes {
		id, j, ok := parseKey(n.key)
		if !ok {
			t.Errorf("node %d has the foreign key %q", n.id, n.key)
			continue
		}
		gr := get(id)
		if gr.nodes[j] {
			t.Errorf("node %s present twice", n.key)
		}
		gr.nodes[j] = true
		want := map[string]lpg.PropertyValue{
			"tx": lpg.Int64Value(id), "j": lpg.Int64Value(int64(j)), "pad": lpg.StringValue(pagedPad(id, j, o.pad)),
		}
		if !slices.Equal(n.labels, []string{"T"}) || !propsEqual(n.props, want) {
			t.Errorf("node %s (id %d): labels %v props %v; want [T] and its written properties", n.key, n.id, n.labels, n.props)
		}
	}
	for _, r := range rels {
		id, j, ok := parseKey(r.src)
		did, dj, dok := parseKey(r.dst)
		if !ok || !dok || did != id || dj != j+1 || r.typ != "R" || !propsEqual(r.props, map[string]lpg.PropertyValue{"tx": lpg.Int64Value(id)}) {
			t.Errorf("relationship %s-[%s %v]->%s is not one a group wrote", r.src, r.typ, r.props, r.dst)
			continue
		}
		get(id).rels++
	}
	for id, gr := range groups {
		full := gr.nodes == [3]bool{true, true, true} && gr.rels == 2
		switch {
		case !full:
			t.Errorf("ATOMICITY: group %d is partial: nodes %v, %d relationships", id, gr.nodes, gr.rels)
		case o.losers[id]:
			t.Errorf("LOSER: group %d of a transaction that never committed survived recovery", id)
		case !o.tried[id]:
			t.Errorf("INVENTED: group %d was never attempted", id)
		case o.delAcked[id]:
			t.Errorf("DURABILITY: group %d survived its acknowledged deletion", id)
		}
	}
	for id := range o.acked {
		if groups[id] == nil && !o.delTried[id] {
			t.Errorf("DURABILITY: acknowledged group %d is absent after recovery", id)
		}
	}
	ctx := t.Context()
	if order, err := g.Order(ctx); err != nil || order != uint64(len(nodes)) {
		t.Errorf("count store order %d (err %v); the scan found %d nodes", order, err, len(nodes))
	}
	if size, err := g.Size(ctx); err != nil || size != uint64(len(rels)) {
		t.Errorf("count store size %d (err %v); the scan found %d relationships", size, err, len(rels))
	}
	return len(groups)
}

func propsEqual(a, b map[string]lpg.PropertyValue) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		w, ok := b[k]
		if !ok || v.Kind() != w.Kind() {
			return false
		}
		vi, vok := v.Int64()
		wi, wok := w.Int64()
		vs, _ := v.String()
		ws, _ := w.String()
		if vok != wok || vi != wi || vs != ws {
			return false
		}
	}
	return true
}

// checkFreshIDs allocates pagedFreshNodes nodes and requires every id to be
// new: unique among themselves and unused by a live node. An id released
// twice by purge (D558's double release) is handed out twice here.
func checkFreshIDs(t *testing.T, g *paged.Graph[string, float64]) {
	t.Helper()
	nodes, _ := dumpPaged(t, g)
	live := make(map[uint64]bool, len(nodes))
	for _, n := range nodes {
		live[n.id] = true
	}
	ctx := t.Context()
	seen := map[uint64]bool{}
	for range pagedFreshNodes / 50 {
		var ids []uint64
		if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			ids = ids[:0]
			for range 50 {
				id, err := tx.CreateNode(ctx, []string{"Fresh"}, nil)
				if err != nil {
					return err
				}
				ids = append(ids, id)
			}
			return nil
		}); err != nil {
			t.Fatalf("allocate fresh nodes: %v", err)
		}
		for _, id := range ids {
			if seen[id] || live[id] {
				t.Errorf("node id %d handed out twice (fresh duplicate %v, live %v)", id, seen[id], live[id])
			}
			seen[id] = true
		}
	}
	if err := g.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		for id := range seen {
			if err := tx.DeleteNode(ctx, id); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("delete fresh nodes: %v", err)
	}
}

// recoverPaged recovers dir, checks it against o, proves it writable and
// checkpointable, and reopens it to the same content. It returns the number
// of groups present.
func recoverPaged(t *testing.T, dir string, o *pagedOracle) int {
	t.Helper()
	s := openPagedStore(t, dir)
	g := s.Paged()
	awaitLosers(t, g)
	groups := checkPaged(t, g, o)
	if t.Failed() {
		closePagedStore(t, s)
		t.FailNow()
	}
	awaitPurge(t, g)
	checkFreshIDs(t, g)
	// The recovered store takes new acknowledged work and a full checkpoint.
	const post = int64(8_000_000)
	if err := g.Update(t.Context(), func(tx *paged.Tx[string, float64]) error {
		return createGroupT(t.Context(), tx, post, o.pad)
	}); err != nil {
		t.Fatalf("commit after recovery: %v", err)
	}
	o.tried[post], o.acked[post] = true, true
	if err := g.Components().Checkpoint.RunOnce(t.Context()); err != nil {
		t.Fatalf("checkpoint after recovery: %v", err)
	}
	closePagedStore(t, s)

	s = openPagedStore(t, dir)
	defer closePagedStore(t, s)
	awaitLosers(t, s.Paged())
	if got := checkPaged(t, s.Paged(), o); got != groups+1 {
		t.Errorf("reopen holds %d groups, want %d", got, groups+1)
	}
	return groups
}

// createGroupT mirrors the helper's createGroup.
func createGroupT(ctx context.Context, tx *paged.Tx[string, float64], id int64, pad int) error {
	var ids [3]uint64
	for j := range 3 {
		nid, _, err := tx.CreateKeyedNode(ctx, fmt.Sprintf("k%d-%d", id, j), []string{"T"}, []paged.Property{
			{Key: "tx", Value: lpg.Int64Value(id)},
			{Key: "j", Value: lpg.Int64Value(int64(j))},
			{Key: "pad", Value: lpg.StringValue(pagedPad(id, j, pad))},
		})
		if err != nil {
			return err
		}
		ids[j] = nid
	}
	for j := range 2 {
		if _, err := tx.CreateRel(ctx, ids[j], ids[j+1], "R", float64(id), []paged.Property{{Key: "tx", Value: lpg.Int64Value(id)}}); err != nil {
			return err
		}
	}
	return nil
}

// requireAcked fails unless the crash landed after acknowledged work, so the
// durability check is not vacuous.
func requireAcked(t *testing.T, o *pagedOracle, minAcked int) {
	t.Helper()
	if len(o.acked) < minAcked {
		t.Fatalf("crash landed after %d acknowledged groups, want at least %d", len(o.acked), minAcked)
	}
}

// verifyTorn requires that every torn page the helper reported fails its
// checksum before recovery, so the FPI scenario cannot pass vacuously.
func verifyTorn(t *testing.T, o *pagedOracle) {
	t.Helper()
	if len(o.torn) != 1 {
		t.Fatalf("helper reported %d torn writes, want 1", len(o.torn))
	}
	tw := o.torn[0]
	var kind pagefile.FileKind
	found := false
	for _, k := range pagefile.FileKinds() {
		if filepath.Base(tw.path) == k.String() {
			kind, found = k, true
		}
	}
	if !found {
		t.Fatalf("torn write to %s, which is no data file", tw.path)
	}
	f, err := os.Open(tw.path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var pg [pagefile.PageSize]byte
	if _, err := f.ReadAt(pg[:], tw.off); err != nil {
		t.Fatalf("read torn page: %v", err)
	}
	if _, err := pagefile.VerifyCRC(&pg, uint64(tw.off)/pagefile.PageSize, kind); err == nil {
		t.Fatalf("torn page %s@%d passes its checksum: the scenario tears nothing", tw.path, tw.off)
	}
}

// pagedSeed returns the fsync-latency seed of one scenario, logged on failure.
func pagedSeed(t *testing.T) uint64 {
	t.Helper()
	seed, err := synclatency.Seed()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("replay with %s=%d", synclatency.EnvSeed, seed)
		}
	})
	return seed
}

// TestPagedCrashWriters kills concurrent writers on a paged store at the page
// write-back, the fuzzy checkpoint and the WAL crashpoints.
func TestPagedCrashWriters(t *testing.T) {
	small := []string{"GOGRAPH_PAGED_CACHE=" + pagedMinCacheBytes, "GOGRAPH_PAGED_TXS=300"}
	ckpt := []string{"GOGRAPH_PAGED_CKPT_MS=20", "GOGRAPH_PAGED_TXS=300"}
	// Over 16 MiB of WAL (the default segment size) so segments roll over and
	// checkpoints reclaim them.
	big := []string{"GOGRAPH_PAGED_TXS=700", "GOGRAPH_PAGED_CKPT_MS=150"}
	for _, tc := range []struct {
		name, point string
		after, pad  int
		env         []string
		torn        bool
	}{
		{name: "page-flush", point: pagedPointWritten, after: 5, pad: 256, env: small},
		{name: "fpi-torn-page", point: pagedPointTorn, pad: 256, env: append([]string{"GOGRAPH_PAGED_TEAR=torn"}, small...), torn: true},
		{name: "checkpoint-flushed", point: checkpoint.CrashpointPagedFlushed, after: 1, pad: 64, env: ckpt},
		{name: "checkpoint-synced", point: checkpoint.CrashpointPagedSynced, after: 1, pad: 64, env: ckpt},
		{name: "checkpoint-recorded", point: checkpoint.CrashpointPagedRecorded, after: 1, pad: 64, env: ckpt},
		{name: "checkpoint-marked", point: checkpoint.CrashpointPagedMarked, after: 1, pad: 64, env: ckpt},
		// Inside the mark (step 5): the control file's temp write and rename.
		{name: "checkpoint-control-tmp", point: "checkpoint.control-tmp-pre-rename", after: 1, pad: 64, env: ckpt},
		{name: "checkpoint-control-renamed", point: "checkpoint.control-renamed-pre-dirfsync", after: 1, pad: 64, env: ckpt},
		{name: "wal-sync", point: "wal.sync.pre-datasync", after: 40, pad: 64, env: ckpt},
		{name: "wal-rollover-flushed", point: "wal.rollover.old-flushed-pre-fsync", pad: 4096, env: big},
		{name: "wal-rollover-switched", point: "wal.rollover.switched-pre-first-frame", pad: 4096, env: big},
		{name: "checkpoint-unlink-partial", point: "checkpoint.unlink-partial", pad: 4096, env: big},
		{name: "checkpoint-unlink-done", point: "checkpoint.unlink-done-pre-dirfsync", pad: 4096, env: big},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			o := newPagedOracle(tc.pad)
			runPagedChild(t, dir, pagedRun{workload: "paged-writers", point: tc.point, after: tc.after, env: tc.env}, o, pagedSeed(t))
			requireAcked(t, o, 20)
			if tc.torn {
				verifyTorn(t, o)
			}
			recoverPaged(t, filepath.Join(dir, pagedStoreSub), o)
		})
	}
}

// TestPagedCrashUndo kills a rollback between two of its steps: an explicit
// rollback, and the restart rollback of a loser left open by a first crash.
func TestPagedCrashUndo(t *testing.T) {
	env := []string{"GOGRAPH_PAGED_TXS=30", "GOGRAPH_PAGED_LOSER=200"}
	t.Run("explicit-rollback", func(t *testing.T) {
		dir := t.TempDir()
		o := newPagedOracle(64)
		runPagedChild(t, dir, pagedRun{workload: "paged-rollback", point: undo.CrashpointCLRLogged, after: 50, env: env}, o, pagedSeed(t))
		requireAcked(t, o, 30)
		recoverPaged(t, filepath.Join(dir, pagedStoreSub), o)
	})
	t.Run("restart-rollback", func(t *testing.T) {
		dir := t.TempDir()
		o := newPagedOracle(64)
		seed := pagedSeed(t)
		runPagedChild(t, dir, pagedRun{workload: "paged-loser", point: pagedPointLoser, env: env}, o, seed)
		requireAcked(t, o, 31)
		// Second crash: inside the rollback pool's undo of the first crash's
		// loser, during the restart.
		runPagedChild(t, dir, pagedRun{workload: "paged-reopen", point: undo.CrashpointCLRLogged, after: 50, env: env}, o, seed)
		recoverPaged(t, filepath.Join(dir, pagedStoreSub), o)
	})
}

// TestPagedCrashPurge kills purge after one record's data-side work and after
// a head advance, for committed deletions and for rolled-back inserts.
func TestPagedCrashPurge(t *testing.T) {
	for _, tc := range []struct {
		name, workload, point string
		after                 int
	}{
		// Countdowns measured with the crashpoint disarmed (60 groups): the 60
		// creating transactions log no purge action and one ADVANCE each; the
		// second phase logs 660 (deletes) or 300 (rolled-back inserts) actions
		// and 60 ADVANCEs. Each countdown lands in the second phase.
		{name: "deletes-record-purged", workload: "paged-purge", point: undo.CrashpointRecordPurged, after: 20},
		{name: "deletes-advance-logged", workload: "paged-purge", point: undo.CrashpointAdvanceLogged, after: 75},
		{name: "aborts-record-purged", workload: "paged-abort", point: undo.CrashpointRecordPurged, after: 20},
		{name: "aborts-advance-logged", workload: "paged-abort", point: undo.CrashpointAdvanceLogged, after: 75},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			o := newPagedOracle(64)
			runPagedChild(t, dir, pagedRun{workload: tc.workload, point: tc.point, after: tc.after, env: []string{"GOGRAPH_PAGED_TXS=60"}}, o, pagedSeed(t))
			requireAcked(t, o, 60)
			// Purge starts only after the second phase is acknowledged.
			if second := len(o.delAcked) + len(o.losers); second != 60 {
				t.Fatalf("second phase acknowledged %d transactions before the crash, want 60", second)
			}
			recoverPaged(t, filepath.Join(dir, pagedStoreSub), o)
		})
	}
}

// TestPagedCrashBulkBuild kills the bulk builder at each crashpoint: before the
// commit point every open refuses the directory and nothing is repaired; after
// it the store holds every input group.
func TestPagedCrashBulkBuild(t *testing.T) {
	const groups = 100
	for _, point := range []string{
		// The build's WAL creation in its staging directory.
		"wal.control.tmp-written-pre-rename", "wal.control.renamed-pre-dirfsync", "wal.segment.spare-created-pre-dirfsync",
		bulk.CrashpointNodes, bulk.CrashpointRelationships, bulk.CrashpointAdjacency,
		bulk.CrashpointIndexes, bulk.CrashpointPublished,
	} {
		t.Run(point, func(t *testing.T) {
			dir := t.TempDir()
			o := newPagedOracle(64)
			runPagedChild(t, dir, pagedRun{workload: "paged-bulk", point: point, env: []string{"GOGRAPH_PAGED_TXS=" + strconv.Itoa(groups)}}, o, pagedSeed(t))
			sdir := filepath.Join(dir, pagedStoreSub)
			if point != bulk.CrashpointPublished {
				// Before the commit point every open refuses the directory and
				// writes nothing: with data files as an uncommitted creation;
				// with only the staging WAL (killed while the build created
				// it, before any data file) as a non-empty build target.
				want := store.ErrUncommittedStore
				if strings.HasPrefix(point, "wal.") {
					want = bulk.ErrTargetNotEmpty
				}
				before := treeListing(t, sdir)
				opts, popts := pagedOpts()
				if _, err := store.OpenPaged(sdir, opts, popts); !errors.Is(err, want) {
					t.Fatalf("OpenPaged after a crash at %s = %v, want %v", point, err, want)
				}
				if after := treeListing(t, sdir); !slices.Equal(before, after) {
					t.Fatalf("the refused open changed the directory:\n%v\n%v", before, after)
				}
				return
			}
			for id := int64(1); id <= groups; id++ {
				o.tried[id], o.acked[id] = true, true
			}
			if got := recoverPaged(t, sdir, o); got != groups {
				t.Fatalf("published store holds %d groups, want %d", got, groups)
			}
		})
	}
}

// TestPagedCrashMigration kills the migration of a legacy store at each
// crashpoint; a rerun completes it and the paged store holds every group the
// legacy store acknowledged.
func TestPagedCrashMigration(t *testing.T) {
	for _, point := range []string{
		migrate.CrashpointGate, migrate.CrashpointStream, migrate.CrashpointSort, migrate.CrashpointIdentity,
		migrate.CrashpointBuild, migrate.CrashpointReplay, migrate.CrashpointPublish,
	} {
		t.Run(point, func(t *testing.T) {
			dir := t.TempDir()
			o := newPagedOracle(64)
			runPagedChild(t, dir, pagedRun{workload: "paged-migrate", point: point, env: []string{"GOGRAPH_PAGED_TXS=40"}}, o, pagedSeed(t))
			requireAcked(t, o, 40)
			sdir := filepath.Join(dir, pagedStoreSub)
			rep, err := migrate.Migrate(t.Context(), migrate.Config[string, float64]{
				Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec(), Dir: sdir, MemoryBytes: migrate.MinMemoryBytes,
			})
			switch {
			case point == migrate.CrashpointPublish && errors.Is(err, migrate.ErrAlreadyMigrated):
			case err != nil:
				t.Fatalf("rerun of the migration after a crash at %s: %v", point, err)
			case point == migrate.CrashpointPublish && !rep.Resumed:
				t.Fatalf("rerun after a crash at the publication did not resume it: %+v", rep)
			}
			if got := recoverPaged(t, sdir, o); got != 40 {
				t.Fatalf("migrated store holds %d groups, want 40", got)
			}
		})
	}
}

// treeListing lists every path under dir with its size, sorted.
func treeListing(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		out = append(out, fmt.Sprintf("%s %d", path, info.Size()))
		return nil
	})
	if err != nil {
		t.Fatalf("list %s: %v", dir, err)
	}
	slices.Sort(out)
	return out
}
