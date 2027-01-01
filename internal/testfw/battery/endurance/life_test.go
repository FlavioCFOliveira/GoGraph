package endurance_test

// One life: the child process that opens the store, checks it and runs the load.

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/storecheck"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

const (
	// lifeMode is the subproc mode of a life.
	lifeMode = "endurance-life"
	// The exit statuses of a life besides 0, which follows a clean end.
	lifeFailed   = 4 // a check failed; standard error names it
	lifeSurvived = 5 // it was to be killed and was not
	// opTimeout bounds one operation, one close and one check of the store: a
	// load that hangs fails.
	opTimeout = 10 * time.Minute
)

// config is what the parent hands to a life.
type config struct {
	Dir, Out string // the store; the directory of the results
	Seed     uint64
	Mix      string
	Fault    string // the injected defect, empty for none
	Life     int
	Kill     bool // the parent ends the life with SIGKILL
	Reopens  int
	RunFor   time.Duration
	Sample   time.Duration
	Samples  int           // the load goes on until it has this many
	Start    time.Time     // of the whole run
	MaxDisk  int64         // bytes the store may use
	MaxWrite int64         // bytes the run may write, 0 for no limit
	Duration time.Duration // of the whole run
}

// mix is one shape of the load.
type mix struct {
	writers, readers, slots, bodyMax int
	cache, checkpoint, walBuffer     int64
	pause                            time.Duration // of a reader after a check, so that the writers get their share
}

// mix returns the shape of the load. A run of seconds has a small working set, so
// that it is complete before the samples count.
func (c *config) mix() mix {
	m := mixes()[c.Mix]
	if c.RunFor < shortDuration {
		m.slots /= 8
	}
	return m
}

func mixes() map[string]mix {
	return map[string]mix{
		"balanced": {writers: 4, readers: 4, slots: 512, bodyMax: 20_000, cache: 64 << 20, checkpoint: 64 << 20, pause: 2 * time.Millisecond},
		"write":    {writers: 8, readers: 2, slots: 256, bodyMax: 20_000, cache: 64 << 20, checkpoint: 64 << 20, pause: 2 * time.Millisecond},
		"read":     {writers: 2, readers: 8, slots: 1024, bodyMax: 20_000, cache: 64 << 20, checkpoint: 32 << 20, pause: 200 * time.Microsecond},
		// The items do not fit in the cache, and checkpoints follow each other closely.
		"smallcache": {writers: 4, readers: 4, slots: 1024, bodyMax: 40_000, cache: 4 << 20, checkpoint: 8 << 20, walBuffer: wal.MinBufferBytes, pause: 2 * time.Millisecond},
	}
}

func (c *config) ackPath() string { return filepath.Join(c.Out, "acks") }

// writtenPath holds the bytes that the lives have written so far, limitPath exists
// once they reached MaxWrite.
func (c *config) writtenPath() string { return filepath.Join(c.Out, "written") }
func (c *config) limitPath() string   { return filepath.Join(c.Out, "write-limit") }

// injectedPath is the file a life creates when it injects the defect Fault.
func (c *config) injectedPath() string { return filepath.Join(c.Out, "injected") }

// runningPath is the file a life creates when its load starts.
func (c *config) runningPath() string { return filepath.Join(c.Out, "running") }

// life is the state of a child process.
type life struct {
	cfg     config
	mix     mix
	writers []*writer
	acks    *os.File // 8 bytes for each writer: the last acknowledged operation
	acked   []atomic.Uint64
	log     *os.File
	o       *store.Opened[string, float64]
	eng     *cypher.Engine
	sampler *sampler
	leaks   leaks
	faulty  atomic.Bool     // the defect was injected
	held    *paged.Snapshot // of faultSnapshot

	stop   atomic.Bool
	full   atomic.Bool  // the write limit is reached: the life ends
	pause  atomic.Int64 // of a writer after an operation, to keep within the write limit
	failed atomic.Bool

	conflicts, cancels, cancelledCommits, tooOld, longReads, checks atomic.Uint64
}

// runLife is the child process: args hold the path of its configuration.
func runLife(args []string) int {
	l := &life{}
	err := l.run(args)
	switch {
	case err != nil:
		l.fail("life", "%v", err)
		return lifeFailed
	case l.failed.Load():
		return lifeFailed
	case l.cfg.Kill && !l.full.Load():
		return lifeSurvived
	}
	return 0
}

// fail reports a failed check and stops the load.
func (l *life) fail(check, format string, args ...any) {
	l.stop.Store(true)
	if l.failed.Swap(true) && check != "life" {
		return // the first failure is the one to read
	}
	line := fmt.Sprintf("FAILED %s: %s\n", check, fmt.Sprintf(format, args...))
	fmt.Fprint(os.Stderr, line)
	l.logf("%s", line)
}

func (l *life) logf(format string, args ...any) {
	if l.log != nil {
		_, _ = fmt.Fprintf(l.log, "%8.1f life %d: %s\n", time.Since(l.cfg.Start).Seconds(), l.cfg.Life, fmt.Sprintf(format, args...))
	}
}

func (l *life) run(args []string) (err error) {
	if len(args) != 1 {
		return fmt.Errorf("want the path of the configuration, got %q", args)
	}
	b, err := os.ReadFile(args[0])
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &l.cfg); err != nil {
		return err
	}
	c := &l.cfg
	l.mix = c.mix()
	if l.log, err = os.OpenFile(filepath.Join(c.Out, "lives.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err != nil {
		return err
	}
	defer func() { _ = l.log.Close() }() // a log of what the exit status and standard error report
	if l.acks, err = os.OpenFile(c.ackPath(), os.O_CREATE|os.O_RDWR, 0o600); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, l.acks.Close()) }()
	l.acked = make([]atomic.Uint64, l.mix.writers)
	for id := range l.mix.writers {
		l.writers = append(l.writers, newWriter(c, id))
		var a [8]byte
		if _, rerr := l.acks.ReadAt(a[:], int64(id)*8); rerr == nil {
			l.acked[id].Store(binary.LittleEndian.Uint64(a[:]))
		}
	}
	if l.sampler, err = newSampler(l); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, l.sampler.close()) }()

	// The life before may have been killed: one operation of each writer may be
	// committed without its acknowledgement.
	if err := l.open(); err != nil {
		return err
	}
	if err := l.verify(1); err != nil {
		return errors.Join(err, l.close())
	}
	for segment := 0; segment <= c.Reopens && !l.failed.Load() && !l.full.Load(); segment++ {
		if err := l.recheck(); err != nil {
			return err
		}
		if segment == 0 {
			if err := os.WriteFile(c.runningPath(), nil, 0o600); err != nil {
				return errors.Join(err, l.close())
			}
		}
		length := c.RunFor / time.Duration(c.Reopens+1)
		if c.Kill && segment == c.Reopens {
			length = 2*length + time.Minute // the parent kills the process before
		}
		l.load(length)
	}
	if l.failed.Load() {
		return l.close()
	}
	if err := l.recheck(); err != nil {
		return err
	}
	return l.close()
}

// recheck closes the store, checks its files, opens it again and compares its
// content: every acknowledged operation is there and nothing else.
//
// Purge must first catch up with the load that has stopped. The file check needs it
// too: it follows at most 4096 versions of a record, and the counters of a writer
// can have more.
func (l *life) recheck() error {
	if err := l.drain(); err != nil {
		return errors.Join(err, l.close())
	}
	if err := l.close(); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	rep, err := storecheck.Check(ctx, storecheck.Input{FS: pagefile.NewOSFS(nil), WALFS: faultfs.OSWALFS{}, Dir: l.cfg.Dir}, storecheck.LevelCrossRef)
	if err != nil {
		return fmt.Errorf("storecheck: %w", err)
	}
	if !rep.OK() {
		text := rep.String()
		return fmt.Errorf("storecheck: the closed store has defects:\n%s", text[:min(len(text), 4000)])
	}
	if err := l.open(); err != nil {
		return err
	}
	if err := l.verify(0); err != nil {
		return errors.Join(err, l.close())
	}
	l.logf("store closed, checked and opened again: %d pages, %d nodes, %d relationships", rep.Stats.Pages, rep.Stats.LiveNodes, rep.Stats.LiveRels)
	return nil
}

// drain waits until purge has nothing left; a snapshot that nobody released stops
// it. It gets the time of the load, at least five seconds.
func (l *life) drain() error {
	limit := min(max(l.cfg.RunFor, 5*time.Second), opTimeout)
	p := l.o.Paged().Components().Purger
	begin := time.Now()
	// The history is that of the last pass; a store just opened has not had one.
	for before := p.Stats().Passes; p.Stats().Passes < before+2 || p.Stats().History > 0; {
		if time.Since(begin) > limit {
			return fmt.Errorf("purge did not catch up in %v without load: %+v", limit, p.Stats())
		}
		p.Notify()
		time.Sleep(5 * time.Millisecond)
	}
	l.logf("purge caught up in %v", time.Since(begin).Round(time.Millisecond))
	return nil
}

func (l *life) open() error {
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	begin := time.Now()
	o, err := store.OpenPagedCtx(ctx, l.cfg.Dir, store.Options[string, float64]{Codec: txn.NewStringCodec(), WeightCodec: txn.NewFloat64WeightCodec()},
		&paged.Options{PageCacheBytes: l.mix.cache, CheckpointWALBytes: l.mix.checkpoint, WALBufferBytes: l.mix.walBuffer, CheckpointInterval: time.Minute})
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	l.o, l.eng = o, cypher.NewEngineWithOpened(o)
	l.logf("opened in %v", time.Since(begin).Round(time.Millisecond))
	return l.setup(ctx)
}

func (l *life) close() error {
	if l.o == nil {
		return nil
	}
	o, eng := l.o, l.eng
	l.o, l.eng = nil, nil
	if l.held != nil {
		o.Paged().EndRead(l.held) // or the store would not close
		l.held = nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	defer cancel()
	if err := errors.Join(eng.CloseCtx(ctx), o.CloseCtx(ctx)); err != nil {
		return fmt.Errorf("close: %w", err)
	}
	return nil
}

// setup creates the schema, the writers and the accounts of a new store.
func (l *life) setup(ctx context.Context) error {
	var n int64
	if err := l.query(ctx, l.eng.RunAny, `MATCH (n) RETURN count(n)`, nil, func(row []expr.Value) error { n = num(row[0]); return nil }); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	for _, q := range []string{
		`CREATE CONSTRAINT writer_id IF NOT EXISTS FOR (w:Writer) REQUIRE w.id IS UNIQUE`,
		`CREATE CONSTRAINT acc_id IF NOT EXISTS FOR (a:Acc) REQUIRE a.id IS UNIQUE`,
		`CREATE CONSTRAINT item_k IF NOT EXISTS FOR (i:Item) REQUIRE i.k IS UNIQUE`,
		`CREATE INDEX item_v IF NOT EXISTS FOR (i:Item) ON (i.v)`,
	} {
		if err := l.query(ctx, l.eng.RunInTxAny, q, nil, nil); err != nil {
			return fmt.Errorf("%s: %w", q, err)
		}
	}
	// One transaction: a store with a node has them all.
	tx, err := l.o.Store().BeginCtx(ctx)
	if err != nil {
		return err
	}
	set := func(key, label string, props map[string]int64) {
		err = errors.Join(err, tx.AddNode(key), tx.SetNodeLabel(key, label))
		for p, v := range props {
			err = errors.Join(err, tx.SetNodeProperty(key, p, lpg.Int64Value(v)))
		}
	}
	for id := range l.mix.writers {
		set(writerKey(id), "Writer", map[string]int64{"id": int64(id), "seq": 0, "n": 0, "sum": 0})
	}
	for id := range accounts {
		set(fmt.Sprintf("a-%d", id), "Acc", map[string]int64{"id": int64(id), "bal": accountBase})
	}
	if err != nil {
		return errors.Join(err, tx.Rollback())
	}
	return tx.CommitCtx(ctx)
}

func writerKey(id int) string { return fmt.Sprintf("w-%d", id) }

// load runs the writers, the readers and the sampler for d, or until a check
// fails.
func (l *life) load(d time.Duration) {
	l.stop.Store(false)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if l.cfg.Fault == faultSnapshot {
		l.held = l.o.Paged().BeginRead()
		if err := l.injected("a snapshot"); err != nil {
			l.fail("life", "%v", err)
		}
	}
	var wg sync.WaitGroup
	seed := func(role, i int) *rand.Rand {
		return rand.New(rand.NewPCG(l.cfg.Seed^uint64(time.Since(l.cfg.Start)), uint64(role<<16+i))) //nolint:gosec // G115, G404: which operation is cancelled or read need not repeat
	}
	for i, w := range l.writers {
		wg.Go(func() { l.write(ctx, w, seed(1, i)) })
	}
	for i := range l.mix.readers {
		wg.Go(func() { l.read(ctx, seed(2, i)) })
	}
	wg.Go(func() { l.readLong(ctx, seed(3, 0)) })
	end := time.Now().Add(d)
	for next := time.Now(); !l.stop.Load(); {
		wait := min(time.Until(next), 100*time.Millisecond)
		if time.Until(end) <= 0 && l.sampler.taken >= l.cfg.Samples && (!l.awaitsFault() || time.Since(end) > opTimeout) {
			break
		}
		if time.Until(next) <= 0 {
			if err := l.sampler.sample(); err != nil {
				l.fail("sample", "%v", err)
			}
			next = time.Now().Add(l.cfg.Sample)
			continue
		}
		time.Sleep(max(wait, time.Millisecond))
	}
	l.stop.Store(true)
	begin := time.Now()
	stuck := time.AfterFunc(opTimeout, func() {
		l.fail("life", "an operation did not end within %v", opTimeout)
		panic("endurance: the load does not stop") // prints every goroutine
	})
	wg.Wait()
	stuck.Stop()
	l.logf("load ended, the last operation %v after the stop: %d conflicts, %d cancelled operations (%d of them had committed), %d checks, %d long reads, %d snapshots too old",
		time.Since(begin).Round(time.Millisecond), l.conflicts.Load(), l.cancels.Load(), l.cancelledCommits.Load(), l.checks.Load(), l.longReads.Load(), l.tooOld.Load())
}

// ack records that operation seq of writer id is committed.
func (l *life) ack(id int, seq uint64) error {
	var a [8]byte
	binary.LittleEndian.PutUint64(a[:], seq)
	if _, err := l.acks.WriteAt(a[:], int64(id)*8); err != nil {
		return err
	}
	l.acked[id].Store(seq)
	return nil
}
