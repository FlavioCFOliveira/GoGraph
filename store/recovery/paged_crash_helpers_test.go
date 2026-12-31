package recovery_test

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// Helpers of the paged-recovery crash tests (sprint 382 task 3481).
//
// A crash is modelled by a copy of the store directory taken while the store
// is open and quiescent: the data files first, then the WAL. With the
// checkpointer held off (no truncation, no control-file change) every page a
// data file holds was written under the WAL rule before the WAL was copied,
// so the copy is a state a kill -9 at that instant leaves. Cutting the copied
// WAL at a record boundary at or above the highest page LSN on disk gives the
// state of an earlier crash, before the later frames reached the disk.

type (
	pGraph  = paged.Graph[string, float64]
	pOpened = store.Opened[string, float64]
)

// pagedOpts returns the engine options of the crash tests: the background
// checkpointer never fires (the tests checkpoint explicitly), and the page
// cache is cacheBytes (0: 8 MiB).
func pagedOpts(cacheBytes int64) *paged.Options {
	if cacheBytes == 0 {
		cacheBytes = 8 << 20
	}
	return &paged.Options{
		PageCacheBytes:     cacheBytes,
		CheckpointInterval: 1000 * time.Hour,
		CheckpointWALBytes: 1 << 40,
		Streams:            16,
	}
}

// openPagedStore opens (or creates) the paged store in dir.
func openPagedStore(ctx context.Context, dir string, popts *paged.Options) (*pOpened, error) {
	return store.OpenPagedCtx(ctx, dir, store.Options[string, float64]{Codec: txn.NewStringCodec()}, popts)
}

// mustOpenPaged opens dir and registers its close.
func mustOpenPaged(t *testing.T, dir string, popts *paged.Options) *pOpened {
	t.Helper()
	o, err := openPagedStore(t.Context(), dir, popts)
	if err != nil {
		t.Fatalf("open paged store %s: %v", dir, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = o.CloseCtx(ctx)
	})
	return o
}

// closePaged closes o and fails the test on error.
func closePaged(t *testing.T, o *pOpened) {
	t.Helper()
	if err := o.CloseCtx(context.Background()); err != nil {
		t.Fatalf("close paged store: %v", err)
	}
}

// crashCopy copies the store directory src to dst as a crash image: every
// file under pages/ first, then every other file (the WAL control file and
// segments). The checkpointer must be idle and no page write may race the
// WAL copy for the image to be a crash state (see the file comment).
func crashCopy(t *testing.T, src, dst string) {
	t.Helper()
	var data, rest []string
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		if strings.HasPrefix(rel, pagefile.PagesDir+string(filepath.Separator)) {
			data = append(data, rel)
		} else {
			rest = append(rest, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", src, err)
	}
	for _, rel := range append(data, rest...) {
		if err := copyFile(filepath.Join(src, rel), filepath.Join(dst, rel)); err != nil {
			t.Fatalf("copy %s: %v", rel, err)
		}
	}
}

// copyDir copies a closed or crash-copied store directory.
func copyDir(t *testing.T, src, dst string) { t.Helper(); crashCopy(t, src, dst) }

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src) //nolint:gosec // G304: path under t.TempDir
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // G304: path under t.TempDir
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// ---- model ----------------------------------------------------------------

type mNode struct {
	labels map[string]bool
	props  map[string]lpg.PropertyValue
	id     uint64
}

type mRel struct {
	props    map[string]lpg.PropertyValue
	src, dst string
	typ      string
}

// model is the committed graph a workload expects: nodes by user key, rels by
// store id.
type model struct {
	nodes  map[string]*mNode
	rels   map[uint64]*mRel
	nextNo int
}

func newModel() *model {
	return &model{nodes: map[string]*mNode{}, rels: map[uint64]*mRel{}}
}

func (m *model) clone() *model {
	c := &model{nodes: make(map[string]*mNode, len(m.nodes)), rels: make(map[uint64]*mRel, len(m.rels)), nextNo: m.nextNo}
	for k, n := range m.nodes {
		c.nodes[k] = &mNode{id: n.id, labels: maps.Clone(n.labels), props: maps.Clone(n.props)}
	}
	for id, r := range m.rels {
		c.rels[id] = &mRel{src: r.src, dst: r.dst, typ: r.typ, props: maps.Clone(r.props)}
	}
	return c
}

func fmtValue(v lpg.PropertyValue) string {
	if i, ok := v.Int64(); ok {
		return fmt.Sprintf("i%d", i)
	}
	if s, ok := v.String(); ok {
		if len(s) > 24 {
			return fmt.Sprintf("s(%d)%s..%s", len(s), s[:8], s[len(s)-8:])
		}
		return "s" + s
	}
	return fmt.Sprintf("?%v", v.Kind())
}

func fmtProps(p map[string]lpg.PropertyValue) string {
	keys := slices.Sorted(maps.Keys(p))
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k + "=" + fmtValue(p[k]))
	}
	return "{" + b.String() + "}"
}

func nodeLine(key string, labels []string, props map[string]lpg.PropertyValue) string {
	slices.Sort(labels)
	return fmt.Sprintf("N %s %v %s", key, labels, fmtProps(props))
}

func relLine(id uint64, src, typ, dst string, props map[string]lpg.PropertyValue) string {
	return fmt.Sprintf("R %d %s-[%s]->%s %s", id, src, typ, dst, fmtProps(props))
}

// lines renders the model canonically.
func (m *model) lines() []string {
	out := make([]string, 0, len(m.nodes)+len(m.rels))
	for k, n := range m.nodes {
		out = append(out, nodeLine(k, slices.Collect(maps.Keys(n.labels)), n.props))
	}
	for id, r := range m.rels {
		out = append(out, relLine(id, r.src, r.typ, r.dst, r.props))
	}
	slices.Sort(out)
	return out
}

// maxNodeID is the highest store id of a node of the model.
func (m *model) maxNodeID() uint64 {
	var hw uint64
	for _, n := range m.nodes {
		hw = max(hw, n.id)
	}
	return hw
}

// state is one committed state of a workload.
type state struct {
	labels map[string]int64
	lines  []string
	ts     uint64
	txid   uint64
	nodes  uint64
	rels   uint64
	nodeHW uint64
}

func (m *model) state(ts uint64) state {
	labels := map[string]int64{}
	for _, n := range m.nodes {
		for l := range n.labels {
			labels[l]++
		}
	}
	return state{ts: ts, labels: labels, lines: m.lines(), nodes: uint64(len(m.nodes)), rels: uint64(len(m.rels)), nodeHW: m.maxNodeID()}
}

// ---- workload -------------------------------------------------------------

var errDeliberateAbort = errors.New("deliberate abort")

// workload drives deterministic random transactions against a paged graph
// and records the committed states.
type workload struct {
	g      *pGraph
	m      *model
	rng    *rand.Rand
	states []state         // states[0] is the initial state
	byTS   map[uint64]int  // commit ts -> index in states
	frozen map[string]bool // keys an open transaction holds: never touched
	aborts int
}

func newWorkload(g *pGraph, seed uint64) *workload {
	m := newModel()
	return &workload{
		g: g, m: m, rng: rand.New(rand.NewPCG(seed, 0x3481)), //nolint:gosec // G404: a seeded, reproducible workload, not a secret
		states: []state{m.state(0)}, byTS: map[uint64]int{}, frozen: map[string]bool{},
	}
}

// liveKeys returns the model's node keys not frozen, sorted.
func (w *workload) liveKeys(m *model) []string {
	keys := make([]string, 0, len(m.nodes))
	for k := range m.nodes {
		if !w.frozen[k] {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

// liveRels returns the ids of the model's rels whose endpoints are not
// frozen, sorted.
func (w *workload) liveRels(m *model) []uint64 {
	ids := make([]uint64, 0, len(m.rels))
	for id, r := range m.rels {
		if !w.frozen[r.src] && !w.frozen[r.dst] {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// run commits n transactions (some deliberately rolled back).
func (w *workload) run(t *testing.T, n int) {
	t.Helper()
	for range n {
		w.one(t)
	}
}

// one runs one transaction of 1–4 random operations; one in eight is rolled
// back by its function (an END-marked rollback).
func (w *workload) one(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	abort := w.rng.IntN(8) == 0
	nops := 1 + w.rng.IntN(4)
	var (
		next *model
		txid uint64
	)
	attempts := 0
	ts, err := w.g.UpdateTS(ctx, func(tx *paged.Tx[string, float64]) error {
		attempts++
		if attempts > 1 {
			return errors.New("transaction re-run: the single-writer workload must not conflict")
		}
		m := w.m.clone()
		for range nops {
			if err := w.op(ctx, tx, m); err != nil {
				return err
			}
		}
		if abort {
			return errDeliberateAbort
		}
		next, txid = m, tx.TxID()
		return nil
	})
	switch {
	case abort:
		if !errors.Is(err, errDeliberateAbort) {
			t.Fatalf("aborted transaction: %v", err)
		}
		w.aborts++
	case err != nil:
		t.Fatalf("transaction: %v", err)
	default:
		if ts == 0 { // it changed nothing: no commit
			if !reflect.DeepEqual(next, w.m) {
				t.Fatal("a transaction with changes returned commit ts 0")
			}
			return
		}
		w.m = next
		w.byTS[ts] = len(w.states)
		st := w.m.state(ts)
		st.txid = txid
		w.states = append(w.states, st)
	}
}

// op applies one random operation to tx and to m.
func (w *workload) op(ctx context.Context, tx *paged.Tx[string, float64], m *model) error {
	keys := w.liveKeys(m)
	kind := w.rng.IntN(10)
	if len(keys) < 2 {
		kind = 0
	}
	switch kind {
	case 0, 1, 2:
		return w.createNode(ctx, tx, m)
	case 3, 4:
		k := keys[w.rng.IntN(len(keys))]
		pk := [...]string{"v", "s", "w"}[w.rng.IntN(3)]
		v := w.value(pk)
		if err := tx.SetNodeProperty(ctx, m.nodes[k].id, pk, v); err != nil {
			return fmt.Errorf("set %s.%s: %w", k, pk, err)
		}
		m.nodes[k].props[pk] = v
	case 5:
		k := keys[w.rng.IntN(len(keys))]
		pk := [...]string{"v", "s", "w"}[w.rng.IntN(3)]
		if _, err := tx.RemoveNodeProperty(ctx, m.nodes[k].id, pk); err != nil {
			return fmt.Errorf("remove %s.%s: %w", k, pk, err)
		}
		delete(m.nodes[k].props, pk)
	case 6:
		// A label change reads the labels of the node's neighbours for the
		// relationship counters, and the commit re-checks them (D593): a
		// neighbour an open transaction has relabelled refuses it. So only a
		// node with no relationship to a frozen node is relabelled — the
		// workload does not touch what the open transaction holds.
		cands := w.detachable(m, keys)
		if len(cands) == 0 {
			return w.createNode(ctx, tx, m)
		}
		k := cands[w.rng.IntN(len(cands))]
		l := [...]string{"A", "B", "C"}[w.rng.IntN(3)]
		n := m.nodes[k]
		if n.labels[l] {
			if _, err := tx.RemoveLabel(ctx, n.id, l); err != nil {
				return fmt.Errorf("remove label %s:%s: %w", k, l, err)
			}
			delete(n.labels, l)
		} else {
			if _, err := tx.AddLabel(ctx, n.id, l); err != nil {
				return fmt.Errorf("add label %s:%s: %w", k, l, err)
			}
			n.labels[l] = true
		}
	case 7, 8:
		src, dst := keys[w.rng.IntN(len(keys))], keys[w.rng.IntN(len(keys))]
		typ := [...]string{"T1", "T2"}[w.rng.IntN(2)]
		props := map[string]lpg.PropertyValue{"w": lpg.Int64Value(w.rng.Int64N(1000))}
		id, err := tx.CreateRel(ctx, m.nodes[src].id, m.nodes[dst].id, typ, 0, toProps(props))
		if err != nil {
			return fmt.Errorf("create rel %s->%s: %w", src, dst, err)
		}
		m.rels[id] = &mRel{src: src, dst: dst, typ: typ, props: props}
	case 9:
		rels := w.liveRels(m)
		if len(rels) > 0 && w.rng.IntN(3) > 0 {
			id := rels[w.rng.IntN(len(rels))]
			if err := tx.DeleteRel(ctx, id); err != nil {
				return fmt.Errorf("delete rel %d: %w", id, err)
			}
			delete(m.rels, id)
			return nil
		}
		cand := w.detachable(m, keys)
		if len(cand) == 0 {
			return w.createNode(ctx, tx, m)
		}
		k := cand[w.rng.IntN(len(cand))]
		if err := tx.DetachDeleteNode(ctx, m.nodes[k].id); err != nil {
			return fmt.Errorf("detach delete %s: %w", k, err)
		}
		delete(m.nodes, k)
		for id, r := range m.rels {
			if r.src == k || r.dst == k {
				delete(m.rels, id)
			}
		}
	}
	return nil
}

// detachable returns the keys of keys with no relationship to a frozen node:
// deleting one of them does not touch a node an open transaction holds.
func (w *workload) detachable(m *model, keys []string) []string {
	adj := map[string]bool{}
	for _, r := range m.rels {
		if w.frozen[r.src] || w.frozen[r.dst] {
			adj[r.src], adj[r.dst] = true, true
		}
	}
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		if !adj[k] {
			out = append(out, k)
		}
	}
	return out
}

// loser is a transaction that writes and never commits.
type loser struct {
	tx   *paged.Tx[string, float64]
	ids  []uint64
	next int
	done bool
}

// rollback ends the loser on the live store (a pooled Tx must not be used
// after it ends, so it is ended once).
func (l *loser) rollback(t *testing.T) {
	t.Helper()
	if l.done {
		return
	}
	l.done = true
	if err := l.tx.Rollback(context.Background()); err != nil {
		t.Errorf("rollback loser: %v", err)
	}
}

// beginLoser starts a transaction that freezes an existing node, updates
// it, and creates n keyed nodes "L…" with a relationship between them; it
// never commits. The workload stops touching the frozen node.
func (w *workload) beginLoser(t *testing.T, n int) *loser {
	t.Helper()
	ctx := t.Context()
	tx, err := w.g.Begin(ctx)
	if err != nil {
		t.Fatalf("begin loser: %v", err)
	}
	l := &loser{tx: tx}
	// Registered after the store's close: runs before it, so a failing test
	// does not leave the close waiting for this transaction.
	t.Cleanup(func() { l.rollback(t) })
	keys := w.liveKeys(w.m)
	if len(keys) > 0 {
		y := keys[len(keys)/2]
		w.frozen[y] = true
		id := w.m.nodes[y].id
		if err := tx.SetNodeProperty(ctx, id, "v", lpg.Int64Value(-1)); err != nil {
			t.Fatalf("loser update %s: %v", y, err)
		}
		if _, err := tx.AddLabel(ctx, id, "LOSER"); err != nil {
			t.Fatalf("loser label %s: %v", y, err)
		}
	}
	w.loserWrite(t, l, n)
	return l
}

// loserWrite makes loser l create n more nodes and link the last two.
func (w *workload) loserWrite(t *testing.T, l *loser, n int) {
	t.Helper()
	ctx := t.Context()
	for range n {
		key := fmt.Sprintf("L%03d", l.next)
		l.next++
		props := map[string]lpg.PropertyValue{"v": w.value("v"), "s": w.value("s")}
		id, _, err := l.tx.CreateKeyedNode(ctx, key, []string{"A", "LOSER"}, toProps(props))
		if err != nil {
			t.Fatalf("loser create %s: %v", key, err)
		}
		l.ids = append(l.ids, id)
	}
	if k := len(l.ids); k >= 2 {
		if _, err := l.tx.CreateRel(ctx, l.ids[k-2], l.ids[k-1], "T1", 0, nil); err != nil {
			t.Fatalf("loser rel: %v", err)
		}
	}
}

// createNode creates a keyed node with random labels and properties.
func (w *workload) createNode(ctx context.Context, tx *paged.Tx[string, float64], m *model) error {
	key := fmt.Sprintf("n%04d", m.nextNo)
	m.nextNo++
	labels := map[string]bool{}
	for _, l := range [...]string{"A", "B"} {
		if w.rng.IntN(2) == 0 {
			labels[l] = true
		}
	}
	props := map[string]lpg.PropertyValue{"v": w.value("v"), "s": w.value("s")}
	id, created, err := tx.CreateKeyedNode(ctx, key, slices.Sorted(maps.Keys(labels)), toProps(props))
	if err != nil {
		return fmt.Errorf("create %s: %w", key, err)
	}
	if !created {
		return fmt.Errorf("create %s: key already present", key)
	}
	m.nodes[key] = &mNode{id: id, labels: labels, props: props}
	return nil
}

// value returns a random value for property key pk: s is a string, long
// (out of line) one time in five; v and w are integers.
func (w *workload) value(pk string) lpg.PropertyValue {
	if pk != "s" {
		return lpg.Int64Value(w.rng.Int64N(1 << 40))
	}
	n := 4 + w.rng.IntN(12)
	if w.rng.IntN(5) == 0 {
		n = 600 + w.rng.IntN(3000)
	}
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('a' + w.rng.IntN(26))
	}
	return lpg.StringValue(string(b))
}

func toProps(p map[string]lpg.PropertyValue) []paged.Property {
	out := make([]paged.Property, 0, len(p))
	for _, k := range slices.Sorted(maps.Keys(p)) {
		out = append(out, paged.Property{Key: k, Value: p[k]})
	}
	return out
}

// ---- reading a recovered store ------------------------------------------

// dumpGraph renders the graph visible to a new transaction of g canonically.
func dumpGraph(t *testing.T, g *pGraph) []string {
	t.Helper()
	ctx := t.Context()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	snap := tx.Snapshot()
	k := g.Kernel()
	toks := g.Tokens()
	resolve := func(kind record.TokenKind, id uint32) string {
		name, ok, err := toks.Resolve(ctx, kind, id)
		if err != nil || !ok {
			t.Fatalf("resolve token %v %d: %v (found %v)", kind, id, err, ok)
		}
		return name
	}
	pc := k.PropertyCursor()
	defer pc.Close()
	readProps := func() map[string]lpg.PropertyValue {
		p := map[string]lpg.PropertyValue{}
		for pc.Next() {
			v, err := pc.Value()
			if err != nil {
				t.Fatalf("property value: %v", err)
			}
			p[resolve(record.TokenPropKey, pc.Key())] = v
		}
		if err := pc.Err(); err != nil {
			t.Fatalf("property cursor: %v", err)
		}
		return p
	}
	keyOf := func(id uint64) string {
		key, ok, err := tx.NodeKey(ctx, id)
		if err != nil || !ok {
			t.Fatalf("key of node %d: %v (found %v)", id, err, ok)
		}
		return key
	}
	var out []string
	nc := k.NodeCursor()
	defer nc.Close()
	nc.Scan(ctx, snap, 0, 0)
	for nc.Next() {
		ids, err := nc.Labels(nil)
		if err != nil {
			t.Fatalf("labels of node %d: %v", nc.ID(), err)
		}
		labels := make([]string, 0, len(ids))
		for _, id := range ids {
			labels = append(labels, resolve(record.TokenLabel, id))
		}
		if err := nc.Properties(pc); err != nil {
			t.Fatalf("properties of node %d: %v", nc.ID(), err)
		}
		out = append(out, nodeLine(keyOf(nc.ID()), labels, readProps()))
	}
	if err := nc.Err(); err != nil {
		t.Fatalf("node scan: %v", err)
	}
	rc := k.RelCursor()
	defer rc.Close()
	rc.Scan(ctx, snap, 0, 0)
	for rc.Next() {
		if err := rc.Properties(pc); err != nil {
			t.Fatalf("properties of rel %d: %v", rc.ID(), err)
		}
		out = append(out, relLine(rc.ID(), keyOf(rc.Source()), resolve(record.TokenRelType, rc.Type()), keyOf(rc.Target()), readProps()))
	}
	if err := rc.Err(); err != nil {
		t.Fatalf("rel scan: %v", err)
	}
	slices.Sort(out)
	return out
}

// checkState compares the graph of o with want: the record contents, the
// count store's node and rel totals, and the node-id high-water.
func checkState(t *testing.T, o *pOpened, want state) {
	t.Helper()
	g := o.Paged()
	// A reader that walks a loser's chain while the rollback restores it can
	// meet two versions with equal (txid, cid) (FINDING 5106/5130 on task
	// 3481, left to the coordinator): read once every loser is rolled back.
	if out := o.PagedRecovery(); out != nil {
		for _, e := range out.Losers {
			awaitLoserRollback(t, g, e.TxID)
		}
	}
	got := dumpGraph(t, g)
	if !slices.Equal(got, want.lines) {
		t.Fatalf("recovered graph differs from the committed state at ts %d:\n%s", want.ts, lineDiff(want.lines, got))
	}
	ctx := t.Context()
	order, err := g.Order(ctx)
	if err != nil {
		t.Fatalf("order: %v", err)
	}
	size, err := g.Size(ctx)
	if err != nil {
		t.Fatalf("size: %v", err)
	}
	if order != want.nodes || size != want.rels {
		t.Fatalf("count store: order %d size %d, want %d %d (state at ts %d)", order, size, want.nodes, want.rels, want.ts)
	}
	checkLabelCounts(t, g, want)
	if hw := g.Components().NodeIDs.HighWater(); hw < want.nodeHW {
		t.Fatalf("node id high-water %d below the highest committed node id %d", hw, want.nodeHW)
	}
	if fl := g.Components().Clock.ReadTS(); fl < want.ts {
		t.Fatalf("clock read ts %d below the last committed ts %d", fl, want.ts)
	}
}

// checkLabelCounts compares the count store's per-label node counts with the
// committed state.
func checkLabelCounts(t *testing.T, g *pGraph, want state) {
	t.Helper()
	ctx := t.Context()
	tx, err := g.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	cc := g.Kernel().Counts(tx.Snapshot(), nil)
	for _, l := range [...]string{"A", "B", "C"} {
		tok, ok, err := g.Tokens().Lookup(ctx, record.TokenLabel, l)
		if err != nil {
			t.Fatal(err)
		}
		var got int64
		if ok {
			if got, _, err = cc.Nodes(ctx, tok); err != nil {
				t.Fatalf("count of label %s: %v", l, err)
			}
		}
		if got != want.labels[l] {
			t.Fatalf("count store: %d nodes labelled %s, want %d (state at ts %d)", got, l, want.labels[l], want.ts)
		}
	}
}

// awaitLoserRollback waits until the rollback of txid ended.
func awaitLoserRollback(t *testing.T, g *pGraph, txid uint64) {
	t.Helper()
	c := g.Components()
	deadline := time.Now().Add(20 * time.Second)
	for {
		st, _ := c.Status.Resolve(txid)
		if st == mvcc.StatusAborted || st == mvcc.StatusAbsent {
			return
		}
		if err := c.Rollback.Err(); err != nil {
			t.Fatalf("rollback pool failed: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatalf("rollback of %#x not finished: status %v, pool %+v", txid, st, c.Rollback.Stats())
		}
		time.Sleep(time.Millisecond)
	}
}

func lineDiff(want, got []string) string {
	var b strings.Builder
	for _, l := range want {
		if !slices.Contains(got, l) {
			fmt.Fprintf(&b, "  missing: %s\n", l)
		}
	}
	for _, l := range got {
		if !slices.Contains(want, l) {
			fmt.Fprintf(&b, "  extra:   %s\n", l)
		}
	}
	return b.String()
}

// ---- WAL ------------------------------------------------------------------

// walRec is one record of a paged WAL.
type walRec struct {
	pos, end uint64
	typ      wal.RecordType
	txid     uint64
	commitTS uint64
}

// scanWAL returns the records of the paged WAL of dir.
func scanWAL(t *testing.T, dir string) []walRec {
	t.Helper()
	log, err := wal.OpenLogWithOptions(filepath.Join(dir, paged.WALFileName), wal.LogOptions{FrameVersion: wal.PagedVersion})
	if err != nil {
		t.Fatalf("open log: %v", err)
	}
	defer func() { _ = log.Close() }()
	var out []walRec
	for f := range log.Frames() {
		rv, err := wal.DecodeRecord(f.Payload)
		if err != nil {
			t.Fatalf("decode record at %d: %v", f.Pos, err)
		}
		r := walRec{pos: f.Pos, end: f.Pos + wal.PagedHeaderSize + uint64(len(f.Payload)), typ: rv.Type(), txid: rv.TxID()}
		if r.typ == wal.RecCommit {
			v, err := wal.DecodeCommitMain(rv.Main())
			if err != nil {
				t.Fatalf("commit main at %d: %v", f.Pos, err)
			}
			r.commitTS = v.CommitTS()
		}
		out = append(out, r)
	}
	if err := log.TailError(); err != nil && !errors.Is(err, wal.ErrTornFrame) {
		t.Fatalf("log tail: %v", err)
	}
	return out
}

// walSegment is one segment file of a WAL and the position of its first
// frame (none: header only).
type walSegment struct {
	path  string
	first uint64
	none  bool
}

// segmentsOf returns the WAL segment files of dir in segment order.
func segmentsOf(t *testing.T, dir string) []walSegment {
	t.Helper()
	segDir := wal.SegmentDir(filepath.Join(dir, paged.WALFileName))
	ents, err := os.ReadDir(segDir)
	if err != nil {
		t.Fatalf("read segment dir: %v", err)
	}
	var out []walSegment
	for _, e := range ents { // zero-padded hexadecimal names: sorted
		if e.IsDir() {
			continue
		}
		sg := walSegment{path: filepath.Join(segDir, e.Name())}
		f, err := os.Open(sg.path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.Seek(segHeaderBytes, io.SeekStart)
		if err == nil {
			var fr wal.Frame
			fr, err = wal.DecodePaged(f)
			sg.first = fr.Pos
		}
		_ = f.Close()
		if err != nil {
			sg.none = true
		}
		out = append(out, sg)
	}
	return out
}

// segHeaderBytes is the WAL segment header (store/wal control.go).
const segHeaderBytes = 32

// segmentAt returns the index of the segment holding logical position pos.
func segmentAt(t *testing.T, segs []walSegment, pos uint64) int {
	t.Helper()
	at := -1
	for i, sg := range segs {
		if !sg.none && sg.first <= pos {
			at = i
		}
	}
	if at < 0 {
		t.Fatalf("no WAL segment holds position %d", pos)
	}
	return at
}

// cutWAL truncates the WAL of dir at logical position pos (a frame boundary,
// or inside a frame for a torn tail) and removes every later segment.
func cutWAL(t *testing.T, dir string, _ []walRec, pos uint64) {
	t.Helper()
	segs := segmentsOf(t, dir)
	i := segmentAt(t, segs, pos)
	if err := os.Truncate(segs[i].path, int64(segHeaderBytes+pos-segs[i].first)); err != nil {
		t.Fatalf("truncate WAL: %v", err)
	}
	for _, sg := range segs[i+1:] {
		if err := os.Remove(sg.path); err != nil {
			t.Fatalf("remove later segment: %v", err)
		}
	}
}

// cutZeros ends the last segment with frames at the last record, as an open does. Unlike cutWAL it
// leaves the empty segment after it, which an open would make again.
func cutZeros(t *testing.T, dir string, recs []walRec) {
	t.Helper()
	end := recs[len(recs)-1].end
	segs := segmentsOf(t, dir)
	sg := segs[segmentAt(t, segs, end)]
	if err := os.Truncate(sg.path, int64(segHeaderBytes+end-sg.first)); err != nil {
		t.Fatalf("truncate WAL: %v", err)
	}
}

// flipWALByte inverts one byte of the WAL of dir at logical position pos.
func flipWALByte(t *testing.T, dir string, _ []walRec, pos uint64) {
	t.Helper()
	segs := segmentsOf(t, dir)
	i := segmentAt(t, segs, pos)
	flipFileByte(t, segs[i].path, int64(segHeaderBytes+pos-segs[i].first))
}

func flipFileByte(t *testing.T, path string, off int64) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // G304: path under t.TempDir
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var b [1]byte
	if _, err := f.ReadAt(b[:], off); err != nil {
		t.Fatal(err)
	}
	b[0] ^= 0xFF
	if _, err := f.WriteAt(b[:], off); err != nil {
		t.Fatal(err)
	}
}

// maxDiskLSN returns the highest page LSN the data files of dir hold.
func maxDiskLSN(t *testing.T, dir string) uint64 {
	t.Helper()
	var hw uint64
	ents, err := os.ReadDir(filepath.Join(dir, pagefile.PagesDir))
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, pagefile.PageSize)
	for _, e := range ents {
		f, err := os.Open(filepath.Join(dir, pagefile.PagesDir, e.Name())) //nolint:gosec // G304: path under t.TempDir
		if err != nil {
			t.Fatal(err)
		}
		for off := int64(0); ; off += pagefile.PageSize {
			if _, err := f.ReadAt(buf, off); err != nil {
				break
			}
			hw = max(hw, binary.LittleEndian.Uint64(buf))
		}
		_ = f.Close()
	}
	return hw
}

// committedAt returns the index of the last workload state whose COMMIT
// record ends at or before cut.
func committedAt(recs []walRec, byTS map[uint64]int, cut uint64) int {
	k := 0
	for _, r := range recs {
		if r.end > cut {
			break
		}
		if i, ok := byTS[r.commitTS]; ok && r.typ == wal.RecCommit {
			k = max(k, i)
		}
	}
	return k
}

// dataPages returns the number of pages of the data files of dir.
func dataPages(t *testing.T, dir string) uint64 {
	t.Helper()
	var n uint64
	ents, err := os.ReadDir(filepath.Join(dir, pagefile.PagesDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		fi, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		n += uint64(fi.Size()) / pagefile.PageSize
	}
	return n
}

// sortedCuts returns the record ends at or above floor, sampled to at most n
// positions (always keeping the first and the last).
func sortedCuts(recs []walRec, floor uint64, n int) []uint64 {
	var all []uint64
	for _, r := range recs {
		if r.end >= floor {
			all = append(all, r.end)
		}
	}
	if len(all) <= n {
		return all
	}
	out := make([]uint64, 0, n)
	for i := range n {
		out = append(out, all[i*(len(all)-1)/(n-1)])
	}
	return slices.CompactFunc(out, func(a, b uint64) bool { return cmp.Compare(a, b) == 0 })
}
