package endurance_test

// The writers and the readers of a life, and the comparison of the whole store.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
)

// The defects that TestChecksDetectDefects injects.
const (
	faultLostWrite = "lost write" // an operation is acknowledged and never runs
	faultTornWrite = "torn write" // an operation commits its counters only
	faultSnapshot  = "snapshot"   // a snapshot stays open
	faultGoroutine = "goroutine"  // goroutines are leaked
	faultFile      = "file"       // open files are leaked
	faultHeap      = "heap"       // memory is leaked
	// The write that is lost or torn is the first one of writer 0 from an operation
	// between these two on, whatever its kind, that changes an item.
	faultFrom, faultTo = 20, 120
)

// leaks holds what an injected defect did.
type leaks struct {
	write  bool // writer 0 lost or tore a write
	files  []*os.File
	memory [][]byte
}

// leak runs before each sample.
func (k *leaks) leak(fault string) error {
	switch fault {
	case faultGoroutine:
		for range 10 {
			go func() { select {} }()
		}
	case faultFile:
		for range 5 {
			f, err := os.Open(os.DevNull)
			if err != nil {
				return err
			}
			k.files = append(k.files, f)
		}
	case faultHeap:
		k.memory = append(k.memory, make([]byte, 8<<20))
	}
	return nil
}

// runner is a method of the engine or of a transaction that runs one statement.
type runner func(ctx context.Context, query string, params map[string]any) (*cypher.Result, error)

func inTx(tx *cypher.ExplicitTx) runner {
	return func(_ context.Context, query string, params map[string]any) (*cypher.Result, error) {
		return tx.ExecAny(query, params)
	}
}

// query runs one statement to its end and hands every row to fn.
func (l *life) query(ctx context.Context, run runner, q string, params map[string]any, fn func(row []expr.Value) error) (err error) {
	res, err := run(ctx, q, params)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, res.Close()) }()
	row := make([]expr.Value, len(res.Columns()))
	for res.Next() {
		if fn == nil {
			continue
		}
		for i := range row {
			row[i] = res.ValueAt(i)
		}
		if err := fn(row); err != nil {
			return err
		}
	}
	return res.Err()
}

// num returns an integer; a value of another kind gives a number no check expects.
func num(v expr.Value) int64 {
	if n, ok := v.(expr.IntegerValue); ok {
		return int64(n)
	}
	return -1 << 40
}

// statement is a part of an operation. The parts run one after the other in a
// transaction, or joined into one autocommit statement; each leaves one row.
type statement struct {
	text   string
	params map[string]any
}

// statements returns o, operation seq of writer w, as statements. The counters
// come last: when a part matches nothing they do not advance.
func statements(w *writer, o *op, after *writer) []statement {
	k := key(w.id, o.slot)
	var s []statement
	if o.from != o.dst {
		s = append(s, statement{`MATCH (x:Acc {id: $from}), (y:Acc {id: $dst}) SET x.bal = x.bal - $amount, y.bal = y.bal + $amount`,
			map[string]any{"from": o.from, "dst": o.dst, "amount": o.amount}})
	}
	switch o.kind {
	case opCreate:
		s = append(s, statement{`MATCH (o:Writer {id: $w}) CREATE (o)-[:OWNS]->(:Item {k: $k, w: $w, s: $s, v: $v, b: $b, bl: $bl, body: $body})`,
			map[string]any{"k": k, "s": o.slot, "v": o.v, "b": after.seq, "bl": o.bodyLen, "body": body(w.id, after.seq, o.bodyLen)}})
	case opValue:
		s = append(s, statement{`MATCH (i:Item {k: $k}) SET i.v = $v`, map[string]any{"k": k, "v": o.v}})
	case opBody:
		s = append(s, statement{`MATCH (i:Item {k: $k}) SET i.b = $b, i.bl = $bl, i.body = $body`,
			map[string]any{"k": k, "b": after.seq, "bl": o.bodyLen, "body": body(w.id, after.seq, o.bodyLen)}})
	case opDelete:
		s = append(s, statement{`MATCH (i:Item {k: $k}) DETACH DELETE i`, map[string]any{"k": k}})
	case opLink:
		s = append(s, statement{`MATCH (i:Item {k: $k}), (j:Item {k: $to}) OPTIONAL MATCH (i)-[r:LINK]->() DELETE r CREATE (i)-[:LINK {q: $b}]->(j)`,
			map[string]any{"k": k, "to": key(w.id, o.to), "b": after.seq}})
	case opUnlink:
		s = append(s, statement{`MATCH (i:Item {k: $k})-[r:LINK]->() DELETE r`, map[string]any{"k": k}})
	}
	return append(s, counters(w, after))
}

func counters(w, after *writer) statement {
	return statement{`MATCH (c:Writer {id: $w}) SET c.seq = $seq, c.n = $n, c.sum = $sum`,
		map[string]any{"w": w.id, "seq": after.seq, "n": after.n, "sum": after.sum}}
}

// write runs the operations of w until the load stops.
func (l *life) write(ctx context.Context, w *writer, r *rand.Rand) {
	for !l.stop.Load() {
		o := w.next()
		before, old := *w, w.slots[o.slot]
		w.apply(&o) // the slots now hold the content after o; before holds the counters
		if err := l.commitOrFail(ctx, &before, &o, w, r, old != w.slots[o.slot]); err != nil {
			l.fail("write", "writer %d, operation %d (%+v): %v", w.id, w.seq, o, err)
			return
		}
		if err := errors.Join(l.visible(ctx), l.ack(w.id, w.seq)); err != nil {
			l.fail("write", "acknowledgement: %v", err)
			return
		}
		if err := l.readBack(ctx, w, o.slot); err != nil {
			l.fail("read back", "writer %d, operation %d (%+v) is acknowledged: %v", w.id, w.seq, o, err)
			return
		}
		for left := time.Duration(l.pause.Load()); left > 0 && !l.stop.Load(); left -= 10 * time.Millisecond {
			time.Sleep(min(left, 10*time.Millisecond))
		}
	}
}

// commitOrFail is commit, or the injected defect: the operation that changes the
// item is lost or commits its counters only.
func (l *life) commitOrFail(ctx context.Context, w *writer, o *op, after *writer, r *rand.Rand, changes bool) error {
	fault := l.cfg.Fault
	if w.id != 0 || l.leaks.write || !changes || w.seq < faultFrom+l.cfg.Seed%(faultTo-faultFrom) || fault != faultLostWrite && fault != faultTornWrite {
		return l.commit(ctx, w, o, after, r)
	}
	l.leaks.write = true
	if fault == faultTornWrite {
		c := counters(w, after)
		if err := l.query(ctx, l.eng.RunInTxAny, c.text, c.params, nil); err != nil {
			return err
		}
	}
	return l.injected("operation %d (%+v)", after.seq, *o)
}

// awaitsFault reports that the load has not come to the operation whose write is to be lost: a
// slow host needs longer than the life lasts.
func (l *life) awaitsFault() bool {
	return (l.cfg.Fault == faultLostWrite || l.cfg.Fault == faultTornWrite) && !l.faulty.Load()
}

// injected records that the defect of the configuration was injected.
func (l *life) injected(format string, args ...any) error {
	defer l.faulty.Store(true)
	return os.WriteFile(l.cfg.injectedPath(), fmt.Appendf(nil, format, args...), 0o600)
}

// readBack requires the item of slot s and the counters of w to be what the
// operation that w has just acknowledged left. The other checks look at a writer
// from time to time and could miss a lost write that a later one covers.
func (l *life) readBack(ctx context.Context, w *writer, s int) error {
	none := num(nil)
	want := []int64{int64(w.seq), w.n, w.sum, none, none, none, none, none, none, none}
	if it := &w.slots[s]; it.live {
		copy(want[3:], []int64{int64(s), it.v, int64(it.body), int64(it.bodyLen), int64(w.id)})
		if it.linked {
			copy(want[8:], []int64{int64(it.weight), int64(it.to)})
		}
	}
	rows := 0
	err := l.query(ctx, l.eng.RunAny, `MATCH (c:Writer {id: $w}) OPTIONAL MATCH (i:Item {k: $k}) OPTIONAL MATCH (x:Writer)-[:OWNS]->(i) OPTIONAL MATCH (i)-[r:LINK]->(j:Item)
RETURN c.seq, c.n, c.sum, i.s, i.v, i.b, i.bl, x.id, r.q, j.s`, map[string]any{"w": w.id, "k": key(w.id, s)}, func(row []expr.Value) error {
		rows++
		got := make([]int64, 0, len(row))
		for _, v := range row {
			got = append(got, num(v))
		}
		if !slices.Equal(got, want) {
			return fmt.Errorf("the store holds operation, items, sum, slot, value, body, length, owner, link and target %v, want %v (%d is none)", got, want, none)
		}
		return nil
	})
	if err == nil && rows != 1 {
		return fmt.Errorf("reading it back gives %d rows, want 1", rows)
	}
	return err
}

// commit runs o until it is committed: a conflict or a cancelled context runs it
// again. The caller stops the load only between operations.
func (l *life) commit(ctx context.Context, w *writer, o *op, after *writer, r *rand.Rand) error {
	begin := time.Now()
	defer func() { l.sampler.writes.observe(time.Since(begin)) }()
	for attempt := 0; ; attempt++ {
		opCtx, cancel := context.WithTimeout(ctx, opTimeout)
		cancelled := r.IntN(50) == 0
		if cancelled {
			cancel()
			opCtx, cancel = context.WithTimeout(ctx, time.Duration(r.IntN(3000))*time.Microsecond)
		}
		err := l.attempt(opCtx, w, o, after, r)
		cancel()
		switch {
		case err == nil:
			return nil
		case errors.Is(err, mvcc.ErrSerializationConflict):
			l.conflicts.Add(1)
		case cancelled && opCtx.Err() != nil:
			// The commit may have become durable before the context ended.
			l.cancels.Add(1)
			if err := l.visible(ctx); err != nil {
				return err
			}
			var seq int64
			if err := l.query(ctx, l.eng.RunAny, `MATCH (c:Writer {id: $w}) RETURN c.seq`, map[string]any{"w": w.id},
				func(row []expr.Value) error { seq = num(row[0]); return nil }); err != nil {
				return fmt.Errorf("read after a cancelled operation: %w", err)
			}
			switch seq {
			case int64(after.seq):
				l.cancelledCommits.Add(1)
				return nil
			case int64(w.seq):
			default:
				return fmt.Errorf("after a cancelled operation the store holds operation %d", seq)
			}
		default:
			return err
		}
		time.Sleep(time.Duration(r.IntN(1+min(attempt, 10))) * time.Millisecond)
	}
}

// attempt runs o once.
func (l *life) attempt(ctx context.Context, w *writer, o *op, after *writer, r *rand.Rand) error {
	if !cypherSlot(o.slot) {
		return l.attemptTxn(ctx, w, o, after)
	}
	parts := statements(w, o, after)
	if r.IntN(2) == 0 { // one autocommit statement
		text, params := "", map[string]any{}
		for i, p := range parts {
			if i > 0 {
				text += ` WITH 1 AS one ` // no row, and no counters, after a part that matched nothing
			}
			text += p.text
			for k, v := range p.params {
				params[k] = v
			}
		}
		return l.query(ctx, l.eng.RunInTxAny, text, params, nil)
	}
	tx, err := l.eng.BeginTx(ctx)
	if err != nil {
		return err
	}
	for _, p := range parts {
		p.params["w"] = w.id
		if err := l.query(ctx, inTx(tx), p.text, p.params, nil); err != nil {
			return errors.Join(err, tx.Rollback())
		}
	}
	return tx.Commit()
}

// visible waits until every commit returned so far is visible to a new snapshot.
// Without a session the engine does not promise it (docs/isolation-design.md §4);
// the checks of the readers rely on it.
func (l *life) visible(ctx context.Context) error {
	g := l.o.Paged()
	return g.AwaitVisible(ctx, g.Components().Clock.Allocated())
}

// attemptTxn runs o through a transaction of store/txn.
func (l *life) attemptTxn(ctx context.Context, w *writer, o *op, after *writer) error {
	tx, err := l.o.Store().BeginCtx(ctx)
	if err != nil {
		return err
	}
	k, me := key(w.id, o.slot), writerKey(w.id)
	set := func(node, prop string, v int64) {
		err = errors.Join(err, tx.SetNodeProperty(node, prop, lpg.Int64Value(v)))
	}
	setBody := func() {
		set(k, "b", int64(after.seq))
		set(k, "bl", int64(o.bodyLen))
		err = errors.Join(err, tx.SetNodeProperty(k, "body", lpg.StringValue(body(w.id, after.seq, o.bodyLen))))
	}
	switch o.kind {
	case opCreate:
		err = errors.Join(tx.AddNode(k), tx.SetNodeLabel(k, "Item"), tx.SetNodeProperty(k, "k", lpg.StringValue(k)))
		set(k, "w", int64(w.id))
		set(k, "s", int64(o.slot))
		set(k, "v", o.v)
		setBody()
		err = errors.Join(err, tx.AddEdge(me, k, 0), tx.SetEdgeLabel(me, k, "OWNS"))
	case opValue:
		set(k, "v", o.v)
	case opBody:
		setBody()
	case opDelete:
		// A node with relationships is not removed.
		err = errors.Join(tx.RemoveEdge(me, k), tx.RemoveNode(k))
	default:
		err = fmt.Errorf("operation kind %d has no transaction form", o.kind)
	}
	set(me, "seq", int64(after.seq))
	set(me, "n", after.n)
	set(me, "sum", after.sum)
	if err != nil {
		return errors.Join(err, tx.Rollback())
	}
	return tx.CommitCtx(ctx)
}

// read runs the checks of a reader until the load stops.
func (l *life) read(ctx context.Context, r *rand.Rand) {
	for !l.stop.Load() {
		begin := time.Now()
		var err error
		switch p := r.IntN(20); {
		case p < 4:
			err = l.checkAccounts(ctx, l.eng.RunAny, nil)
		case p < 8:
			err = l.checkWriter(ctx, l.eng.RunAny, r.IntN(l.mix.writers), nil)
		case p < 19:
			err = l.checkItem(ctx, r.IntN(l.mix.writers), r.IntN(l.mix.slots))
		default:
			err = l.checkIndex(ctx, r.Int64N(valueRange))
		}
		l.sampler.reads.observe(time.Since(begin))
		l.checks.Add(1)
		if errors.Is(err, mvcc.ErrSnapshotTooOld) {
			l.tooOld.Add(1)
			err = nil
		}
		if err != nil {
			l.fail("read", "%v", err)
			return
		}
		time.Sleep(l.mix.pause)
	}
}

// checkAccounts requires the constant sum. It appends what it read to seen.
func (l *life) checkAccounts(ctx context.Context, run runner, seen *[]int64) error {
	return l.query(ctx, run, `MATCH (a:Acc) RETURN count(a), sum(a.bal), sum(a.bal * a.id)`, nil, func(row []expr.Value) error {
		if n, sum := num(row[0]), num(row[1]); n != accounts || sum != accounts*accountBase {
			return fmt.Errorf("%d accounts hold %d, want %d and %d", n, sum, accounts, accounts*accountBase)
		}
		if seen != nil {
			*seen = append(*seen, num(row[2]))
		}
		return nil
	})
}

// checkWriter requires the counters of a writer to match its items and to be no
// older than the last operation acknowledged before the statement. The counters are
// read once, before the items: read again for each row, a node that changes all
// the time costs a walk down its versions every time.
func (l *life) checkWriter(ctx context.Context, run runner, id int, seen *[]int64) error {
	acked := int64(l.acked[id].Load())
	rows := 0
	err := l.query(ctx, run, `MATCH (c:Writer {id: $w}) WITH c, c.seq AS seq, c.n AS n, c.sum AS sum OPTIONAL MATCH (c)-[:OWNS]->(i:Item) RETURN seq, n, sum, count(i), coalesce(sum(i.v), 0)`,
		map[string]any{"w": id}, func(row []expr.Value) error {
			rows++
			seq, n, sum, items, itemSum := num(row[0]), num(row[1]), num(row[2]), num(row[3]), num(row[4])
			if n != items || sum != itemSum {
				return fmt.Errorf("writer %d, operation %d: the counters say %d items with sum %d, the items are %d with sum %d", id, seq, n, sum, items, itemSum)
			}
			if seen == nil && seq < acked {
				return fmt.Errorf("writer %d: a statement reads operation %d after %d was acknowledged", id, seq, acked)
			}
			if seen != nil {
				*seen = append(*seen, seq, n, sum)
			}
			return nil
		})
	if err == nil && rows != 1 {
		return fmt.Errorf("writer %d has %d rows", id, rows)
	}
	return err
}

// checkItem requires an item, if it is there, to be whole.
func (l *life) checkItem(ctx context.Context, w, s int) error {
	rows := 0
	return l.query(ctx, l.eng.RunAny, `MATCH (i:Item {k: $k}) OPTIONAL MATCH (i)-[r:LINK]->(j:Item) RETURN i.w, i.s, i.b, i.bl, i.body, count(r), min(j.w)`,
		map[string]any{"k": key(w, s)}, func(row []expr.Value) error {
			rows++
			if rows > 1 {
				return fmt.Errorf("item %s is there twice", key(w, s))
			}
			if err := checkBody(w, s, row); err != nil {
				return err
			}
			if links := num(row[5]); links > 1 || links == 1 && num(row[6]) != int64(w) {
				return fmt.Errorf("item %s has %d links, to an item of writer %v", key(w, s), links, row[6])
			}
			return nil
		})
}

// checkBody checks the columns w, s, b, bl and body of an item.
func checkBody(w, s int, row []expr.Value) error {
	seq, n := num(row[2]), num(row[3])
	got, ok := row[4].(expr.StringValue)
	if num(row[0]) != int64(w) || num(row[1]) != int64(s) || seq <= 0 || n < 0 || !ok || string(got) != body(w, uint64(seq), int(n)) {
		return fmt.Errorf("item %s holds writer %v, slot %v and a body of %d bytes that operation %d did not write (length %d)", key(w, s), row[0], row[1], len(got), seq, n)
	}
	return nil
}

// checkIndex requires an index and a scan to agree in one snapshot.
func (l *life) checkIndex(ctx context.Context, v int64) (err error) {
	tx, err := l.eng.BeginReadTx(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, tx.Rollback()) }()
	var n [2]int64
	for i, q := range []string{`MATCH (i:Item) WHERE i.v = $v RETURN count(i)`, `MATCH (i:Item) WHERE i.v + 0 = $v RETURN count(i)`} {
		if err := l.query(ctx, inTx(tx), q, map[string]any{"v": v}, func(row []expr.Value) error { n[i] = num(row[0]); return nil }); err != nil {
			return err
		}
	}
	if n[0] != n[1] {
		return fmt.Errorf("value %d: the index finds %d items, a scan %d", v, n[0], n[1])
	}
	return nil
}

// readLong holds read transactions open for up to a sixtieth of the segment and
// requires each to read the same from its start to its end.
func (l *life) readLong(ctx context.Context, r *rand.Rand) {
	hold := min(l.cfg.RunFor/time.Duration(60*(l.cfg.Reopens+1))+50*time.Millisecond, 30*time.Second)
	for !l.stop.Load() {
		if err := l.oneLongRead(ctx, time.Duration(r.Int64N(int64(hold)))); err != nil {
			l.fail("long read", "%v", err)
			return
		}
	}
}

func (l *life) oneLongRead(ctx context.Context, hold time.Duration) (err error) {
	tx, err := l.eng.BeginReadTx(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, tx.Rollback()) }()
	var first []int64
	for i := range 4 {
		var seen []int64
		err := l.checkAccounts(ctx, inTx(tx), &seen)
		for w := 0; w < l.mix.writers && err == nil; w++ {
			err = l.checkWriter(ctx, inTx(tx), w, &seen)
		}
		if errors.Is(err, mvcc.ErrSnapshotTooOld) {
			l.tooOld.Add(1)
			return nil
		}
		if err != nil {
			return err
		}
		if i == 0 {
			first = seen
		} else if fmt.Sprint(seen) != fmt.Sprint(first) {
			return fmt.Errorf("one read transaction read %v and later %v", first, seen)
		}
		for end := time.Now().Add(hold / 4); time.Now().Before(end) && !l.stop.Load(); {
			time.Sleep(5 * time.Millisecond)
		}
	}
	l.longReads.Add(1)
	return nil
}

// verify compares the whole store with the content that the operations give.
// Each writer may be at most ahead operations past its acknowledgement.
func (l *life) verify(ahead uint64) error {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	begin := time.Now()
	run := l.eng.RunAny
	seqs := map[int]int64{}
	if err := l.query(ctx, run, `MATCH (c:Writer) RETURN c.id, c.seq, c.n, c.sum`, nil, func(row []expr.Value) error {
		id, seq := int(num(row[0])), num(row[1])
		if id < 0 || id >= len(l.writers) || seq < 0 {
			return fmt.Errorf("unknown writer %v at operation %v", row[0], row[1])
		}
		if acked := l.acked[id].Load(); uint64(seq) < acked || uint64(seq) > acked+ahead {
			return fmt.Errorf("writer %d: the store holds operation %d, %d were acknowledged", id, seq, acked)
		}
		w := l.writers[id]
		if uint64(seq) < w.seq {
			return fmt.Errorf("writer %d: the store went back from operation %d to %d", id, w.seq, seq)
		}
		w.replay(uint64(seq))
		seqs[id] = seq
		if num(row[2]) != w.n || num(row[3]) != w.sum {
			return fmt.Errorf("writer %d at operation %d: counters %v and %v, want %d and %d", id, seq, row[2], row[3], w.n, w.sum)
		}
		return l.ack(id, uint64(seq))
	}); err != nil {
		return fmt.Errorf("writers: %w", err)
	}
	if len(seqs) != len(l.writers) {
		return fmt.Errorf("%d writers, want %d", len(seqs), len(l.writers))
	}

	var items, links int64
	for _, w := range l.writers {
		items += w.n
		for i := range w.slots {
			if w.slots[i].linked {
				links++
			}
		}
	}
	seen := map[string]bool{}
	if err := l.query(ctx, run, `MATCH (i:Item) RETURN i.w, i.s, i.b, i.bl, i.body, i.k, i.v`, nil, func(row []expr.Value) error {
		s, k, err := l.slot(row[0], row[1])
		if err != nil {
			return err
		}
		if got, ok := row[5].(expr.StringValue); !ok || string(got) != k || seen[k] {
			return fmt.Errorf("item %v found at the place of %s, seen before: %t", row[5], k, seen[k])
		}
		seen[k] = true
		if num(row[6]) != s.v || num(row[2]) != int64(s.body) || num(row[3]) != int64(s.bodyLen) {
			return fmt.Errorf("item %s: value %v and body of operation %v, %v bytes; want %+v", k, row[6], row[2], row[3], *s)
		}
		return checkBody(int(num(row[0])), int(num(row[1])), row)
	}); err != nil {
		return fmt.Errorf("items: %w", err)
	}
	if int64(len(seen)) != items {
		return fmt.Errorf("items: %d, want %d", len(seen), items)
	}
	var found int64
	if err := l.query(ctx, run, `MATCH (i:Item)-[r:LINK]->(j) RETURN i.w, i.s, j.w, j.s, r.q`, nil, func(row []expr.Value) error {
		s, k, err := l.slot(row[0], row[1])
		if err != nil {
			return err
		}
		found++
		if !s.linked || num(row[2]) != num(row[0]) || num(row[3]) != int64(s.to) || num(row[4]) != int64(s.weight) {
			return fmt.Errorf("item %s has a link of operation %v to item %v of writer %v; want %+v", k, row[4], row[3], row[2], *s)
		}
		return nil
	}); err != nil {
		return fmt.Errorf("links: %w", err)
	}
	if found != links {
		return fmt.Errorf("links: %d, want %d", found, links)
	}

	for _, c := range []struct {
		query string
		want  int64
	}{
		{`MATCH (c:Writer)-[:OWNS]->(i:Item) WHERE c.id = i.w RETURN count(*)`, items},
		{`MATCH ()-[r]->() RETURN count(r)`, items + links},
		{`MATCH (n) RETURN count(n)`, items + accounts + int64(len(l.writers))},
	} {
		if err := l.query(ctx, run, c.query, nil, func(row []expr.Value) error {
			if num(row[0]) != c.want {
				return fmt.Errorf("%s gives %v, want %d", c.query, row[0], c.want)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	if err := l.query(ctx, run, `MATCH (a:Acc) RETURN a.id, a.bal`, nil, func(row []expr.Value) error {
		id, want := num(row[0]), int64(accountBase)
		for _, w := range l.writers {
			want += w.acc[max(0, min(id, accounts-1))]
		}
		if num(row[1]) != want {
			return fmt.Errorf("account %d holds %v, want %d", id, row[1], want)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := l.checkAccounts(ctx, run, nil); err != nil {
		return err
	}
	l.logf("content compared in %v: %d items, %d links, operations %v", time.Since(begin).Round(time.Millisecond), items, links, seqs)
	return nil
}

// slot returns the expected content of the item of slot s of writer w.
func (l *life) slot(w, s expr.Value) (*slot, string, error) {
	i, j := num(w), num(s)
	if i < 0 || i >= int64(len(l.writers)) || j < 0 || j >= int64(l.mix.slots) || !l.writers[i].slots[j].live {
		return nil, "", fmt.Errorf("an item of writer %v, slot %v, should not be there", w, s)
	}
	return &l.writers[i].slots[j], key(int(i), int(j)), nil
}
