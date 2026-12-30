package migrate

// The publication of a migrated store on the simulated disk (rmp #4093): an fsync fails, or the
// process ends, at any point of it; then the program is started, the migration is run again, a
// commit is acknowledged, the power fails, and the documented steps follow. Nothing acknowledged
// may be missing, and no store may be served that lacks the end of the old log.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/codec"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/faultfs"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

const (
	dir4093      = "/sim/store"
	original4093 = "the old store" // what its log holds
)

// What the node of the store holds.
const (
	built4093    = 1 // after the build, without the end of the old log
	migrated4093 = 2 // after the replay
)

var errDied4093 = errors.New("the process died")

// fault4093 is what happens to a process: its nth change fails when it is an fsync (fsync), and it
// dies `after` changes later (0: in it, negative: never). n 0: nothing happens.
type fault4093 struct {
	n     int64
	after int64
	fsync bool
	// inPublication counts the changes from the first of the publication on. How many come before it
	// differs from run to run, for the store writes in the background as well.
	inPublication bool
}

// startsPublication reports whether op is the first change of the publication.
func startsPublication(op faultfs.Op) bool {
	return op.Kind == faultfs.KindRename && strings.HasPrefix(op.Path, dir4093+StagingSuffix+"/"+pagefile.MigrationMark)
}

// fromPublication returns f, whose n counts all changes, with n counted from change first on, the first
// of the publication, unless it is before that.
func (f fault4093) fromPublication(first int64) fault4093 {
	if first > 0 && f.n >= first {
		f.n, f.inPublication = f.n-first+1, true
	}
	return f
}

func (f fault4093) String() string {
	return fmt.Sprintf("change %d (of the publication %t, fsync fails %t), death after %d", f.n, f.inPublication, f.fsync, f.after)
}

// proc4093 is one process on the disk.
type proc4093 struct {
	c     *faultfs.Controller
	d     *simdisk.Disk
	dead  atomic.Bool
	count atomic.Int64
	hit   atomic.Pointer[faultfs.Op]
	log   func(faultfs.Op)
}

func start4093(r *rand.Rand, d *simdisk.Disk, f fault4093) *proc4093 {
	p := &proc4093{c: faultfs.NewController(faultfs.Config{Rand: r}), d: d}
	p.c.FailOn(func(op faultfs.Op) error {
		switch op.Kind {
		case faultfs.KindOpen, faultfs.KindRead, faultfs.KindStat, faultfs.KindSeek, faultfs.KindClose, faultfs.KindReadDir:
			return nil
		}
		if p.dead.Load() {
			return errDied4093
		}
		if p.log != nil {
			p.log(op)
		}
		if f.inPublication && p.count.Load() == 0 && !startsPublication(op) {
			return nil
		}
		n := p.count.Add(1)
		if f.n == 0 || n < f.n {
			return nil
		}
		if n == f.n {
			p.hit.Store(&op)
			if f.fsync {
				switch op.Kind {
				case faultfs.KindSync:
					d.ArmSyncFaultForPath(op.Path)
				case faultfs.KindSyncDir:
					d.ArmDirSyncFaultForPath(op.Path)
					d.ArmParentDirSyncFaultForPath(op.Path)
				}
				return nil
			}
		} else {
			p.disarm()
		}
		if f.after >= 0 && n > f.n+f.after || !f.fsync {
			p.dead.Store(true)
			if op.Kind == faultfs.KindSync {
				d.SyncBegun(op.Path)
			}
			d.CrashProcess()
			return errDied4093
		}
		return nil
	})
	return p
}

func (p *proc4093) disarm() {
	p.d.ArmSyncFaultForPath("")
	p.d.ArmDirSyncFaultForPath("")
	p.d.ArmParentDirSyncFaultForPath("")
}

// end kills the process.
func (p *proc4093) end() {
	if p.dead.CompareAndSwap(false, true) {
		p.d.CrashProcess()
	}
	p.disarm()
}

func (p *proc4093) options() *paged.Options {
	return &paged.Options{
		FS: p.c.PageFS(p.d.PageFS()), WALFS: p.c.WALFS(p.d.WALFS()), PageCacheBytes: paged.MinPageCacheBytes, Streams: 2,
		CheckpointInterval: 1000 * time.Hour, CheckpointWALBytes: 1 << 40,
	}
}

var names4093 = pagefile.CodecNames{Key: codec.Name(codec.Int()), Weight: codec.Name(codec.Int64Weight())}

// migrate does what [Migrate] does with the directories; the old store is a file with a text.
func (p *proc4093) migrate(ctx context.Context) error {
	fsys := p.c.PageFS(p.d.PageFS())
	pub := &publisher{fsys: fsys, dirs: fsys, print: func(dir string) (string, error) {
		b, err := p.d.ReadFile(dir + "/wal")
		return fmt.Sprintf("%x", b), err
	}}
	done, err := pub.resume(dir4093, func(string) (func() error, error) { return func() error { return nil }, nil })
	if err != nil || done {
		return err
	}
	staging := dir4093 + StagingSuffix
	if err := pub.begin(staging); err != nil {
		return err
	}
	weight, err := record.DetectWeightEncoding[int64](codec.Int64Weight(), record.WeightCopyDefault)
	if err != nil {
		return err
	}
	po := p.options()
	if _, err := bulk.Build(ctx, staging, &bulk.Input{Nodes: func(func(*bulk.Node, error) bool) {}}, bulk.BuildOptions{
		Weight: weight, Codecs: names4093, FS: po.FS, WALFS: po.WALFS,
		MemoryBytes: 2 * bulk.MinBuildPageCacheBytes, PageCacheBytes: bulk.MinBuildPageCacheBytes,
	}); err != nil {
		return err
	}
	for v := int64(built4093); v <= migrated4093; v++ {
		if err := p.write(ctx, staging, weight, v); err != nil {
			return err
		}
	}
	if err := pub.complete(dir4093); err != nil {
		return err
	}
	return pub.publish(dir4093)
}

// write commits the value v to the store in dir as the replay does, below the gate of the open.
func (p *proc4093) write(ctx context.Context, dir string, weight pagefile.WeightEncoding, v int64) error {
	po := p.options()
	po.Weight, po.Codecs = &weight, &names4093
	c, err := paged.Assemble(ctx, dir, po)
	if err != nil {
		return err
	}
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := c.Start(ctx); err != nil {
		return errors.Join(err, c.Close(closeCtx))
	}
	g, err := paged.New[int, int64](c, paged.Config[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()})
	if err != nil {
		return errors.Join(err, c.Close(closeCtx))
	}
	err = set4093(ctx, g, v)
	if err == nil {
		err = c.Checkpoint.RunOnce(ctx)
	}
	return errors.Join(err, g.Close(closeCtx))
}

func set4093(ctx context.Context, g *paged.Graph[int, int64], v int64) error {
	return g.Update(ctx, func(tx *paged.Tx[int, int64]) error {
		id, _, err := tx.MergeNode(ctx, 1)
		if err != nil {
			return err
		}
		return tx.SetNodeProperty(ctx, id, "v", value.Int64Value(v))
	})
}

// open opens the store as a program does.
func (p *proc4093) open(ctx context.Context) (*store.Opened[int, int64], error) {
	return store.OpenPagedCtx(ctx, dir4093, store.Options[int, int64]{Codec: codec.Int(), WeightCodec: codec.Int64Weight()}, p.options())
}

func bury4093(o *store.Opened[int, int64]) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
	defer cancel()
	_ = o.CloseCtx(ctx) // the disk refuses the dead process
}

// host4093 is the machine, and what its operator knows.
type host4093 struct {
	t       *testing.T
	env     *testfw.Env
	d       *simdisk.Disk
	acked   int64 // the last acknowledged value; 0 before the first
	moved   int
	history []string
}

func newHost4093(t *testing.T, env *testfw.Env) *host4093 {
	t.Helper()
	h := &host4093{t: t, env: env, d: simdisk.NewDisk(env.Rand().Uint64(), 0)}
	h.d.SetDirSyncFaultLoses(true)
	fsys := h.d.PageFS()
	f := func(errs ...error) {
		t.Helper()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
	}
	f(fsys.MkdirAll(dir4093+"/snapshot"), fsys.SyncDir("/"))
	w, err := fsys.OpenFile(dir4093+"/wal", os.O_CREATE|os.O_RDWR, pagefile.Buffered)
	f(err)
	_, err = w.WriteAt([]byte(original4093), 0)
	f(err, w.Sync(), w.Close(), fsys.SyncDir(dir4093), fsys.SyncDir("/sim"))
	return h
}

func (h *host4093) note(format string, args ...any) {
	h.history = append(h.history, fmt.Sprintf(format, args...))
}

// migrate runs the migration in a process with fault f.
func (h *host4093) migrate(f fault4093) error {
	p := start4093(h.env.Fork(), h.d, f)
	err := p.migrate(h.t.Context())
	hit := ""
	if op := p.hit.Load(); op != nil {
		hit = op.String()
	}
	p.end()
	h.note("migrate, %v [%s]: %v", f, hit, err)
	return err
}

// serve starts the program. When it gets a store it checks it, and commits a value. It reports
// whether there was a store.
func (h *host4093) serve() bool {
	h.t.Helper()
	p := start4093(h.env.Fork(), h.d, fault4093{})
	defer p.end()
	o, err := p.open(h.t.Context())
	if err != nil {
		h.note("open: %v", err)
		return false
	}
	defer bury4093(o)
	want := max(h.acked, migrated4093)
	var got int64
	tx, err := o.Paged().Begin(h.t.Context())
	if err == nil {
		var id uint64
		var ok bool
		if id, ok, err = tx.NodeID(h.t.Context(), 1); err == nil && ok {
			var pv value.PropertyValue
			if pv, _, err = tx.View().NodePropertyOf(h.t.Context(), graph.NodeID(id), "v"); err == nil {
				got, _ = pv.Int64()
			}
		}
		_ = tx.Rollback(h.t.Context()) // it read only
	}
	if err != nil || got != want {
		h.t.Errorf("the store holds %d, %v, want %d\n%s", got, err, want, strings.Join(h.history, "\n"))
		return true
	}
	if err := set4093(h.t.Context(), o.Paged(), want+1); err != nil {
		h.t.Errorf("commit: %v\n%s", err, strings.Join(h.history, "\n"))
		return true
	}
	h.acked = want + 1
	h.note("open: acknowledged %d", h.acked)
	return true
}

// names lists the directories, with the marks in them.
func (h *host4093) names() string {
	es, _ := h.d.ReadDir("/sim")
	out := make([]string, 0, len(es))
	for _, e := range es {
		in, _ := h.d.ReadDir("/sim/" + e.Name())
		what := "other"
		if len(in) == 0 {
			what = "empty"
		}
		for _, f := range in {
			if f.Name() == pagefile.PagesDir && what == "other" {
				what = "store"
			}
			if strings.HasPrefix(f.Name(), pagefile.MigrationMark) {
				what = f.Name()
			}
		}
		if what == "other" && e.Name() != "store.v2-backup" {
			for _, f := range in {
				what += " " + f.Name()
			}
		}
		out = append(out, e.Name()+": "+what)
	}
	return fmt.Sprint(out)
}

func (h *host4093) powerFails() {
	before := h.names()
	h.d.CrashHost()
	h.note("the power fails; there was %s, there is %s", before, h.names())
	h.wantOriginal()
}

// wantOriginal fails the test when the old store has no name: nobody here deletes it (rmp #4162).
func (h *host4093) wantOriginal() {
	h.t.Helper()
	es, err := h.d.ReadDir("/sim")
	for _, e := range es {
		if b, err := h.d.ReadFile("/sim/" + e.Name() + "/wal"); err == nil && string(b) == original4093 {
			return
		}
	}
	h.t.Errorf("the old store is gone (%v)\n%s", err, strings.Join(h.history, "\n"))
}

// finish follows the documents: the migration is run until it reports success or that the store is
// migrated, then the program starts; and all that once more after a power failure.
func (h *host4093) finish() {
	h.t.Helper()
	for range 2 {
		err := h.migrate(fault4093{})
		if errors.Is(err, ErrStoreInTheWay) && h.moveRemainsAway(err) {
			err = h.migrate(fault4093{})
		}
		if err != nil && !errors.Is(err, ErrAlreadyMigrated) {
			h.t.Errorf("a run without a fault: %v\n%s", err, strings.Join(h.history, "\n"))
			return
		}
		if !h.serve() {
			h.t.Errorf("no store after a migration that reported success\n%s", strings.Join(h.history, "\n"))
			return
		}
		h.powerFails()
	}
	if !h.serve() { // the mark may have come back: one more run, and nothing is lost
		if err := h.migrate(fault4093{}); err != nil {
			h.t.Errorf("the last run: %v\n%s", err, strings.Join(h.history, "\n"))
		}
		if !h.serve() {
			h.t.Errorf("no store in the end\n%s", strings.Join(h.history, "\n"))
		}
	}
}

// moveRemainsAway follows the advice of err: the staging directory is moved away. A power failure
// can leave single files of one that was being deleted. It must not hold a store.
func (h *host4093) moveRemainsAway(err error) bool {
	staging := dir4093 + StagingSuffix
	fsys := h.d.PageFS()
	s, lerr := (&publisher{fsys: fsys, dirs: fsys}).look(staging)
	if lerr != nil || s.stage != stageOther || !strings.Contains(err.Error(), "move it away") {
		return false
	}
	h.moved++
	h.note("%s moved away", staging)
	return errors.Join(fsys.Rename(staging, fmt.Sprintf("/sim/away%d", h.moved)), fsys.SyncDir("/sim")) == nil
}

// changes4093 returns the changes that a migration without a fault makes, and the first of the
// publication.
func changes4093(t *testing.T, env *testfw.Env) (ops []faultfs.Op, publication int64) {
	t.Helper()
	h := newHost4093(t, env)
	p := start4093(env.Fork(), h.d, fault4093{})
	p.log = func(op faultfs.Op) {
		ops = append(ops, op)
		if publication == 0 && startsPublication(op) {
			publication = int64(len(ops))
		}
	}
	if err := p.migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.end()
	return ops, publication
}

// TestPublicationWithOneFault lets each change of the publication be the last of the process, and
// each of its fsyncs fail, seen or not; in the soak layer also every change before it.
func TestPublicationWithOneFault(t *testing.T) {
	env := testfw.Begin(t)
	ops, first := changes4093(t, env)
	from := first
	// An fsync after the mark, and one after each rename: the name of the backup is durable before the
	// store takes the one of the original.
	kinds := make([]faultfs.Kind, 0, len(ops))
	for _, op := range ops[max(from-1, 0):] {
		kinds = append(kinds, op.Kind)
	}
	if want := []faultfs.Kind{faultfs.KindRename, faultfs.KindSyncDir, faultfs.KindRename, faultfs.KindSyncDir, faultfs.KindRename, faultfs.KindSyncDir, faultfs.KindRemove}; from == 0 || !slices.Equal(kinds, want) {
		t.Errorf("the publication does %v, want %v", kinds, want)
		from = max(int64(len(ops))-3, 1)
	}
	if testfw.Layer() != testfw.Short {
		from = 1
	}
	runs := 0
	for n := from; n <= int64(len(ops)); n++ {
		faults := []fault4093{{n: n}}
		if k := ops[n-1].Kind; k == faultfs.KindSync || k == faultfs.KindSyncDir {
			for _, after := range []int64{0, 1, 2, -1} {
				faults = append(faults, fault4093{n: n, after: after, fsync: true})
			}
		}
		for _, f := range faults {
			for _, power := range []bool{false, true} {
				h := newHost4093(t, env)
				_ = h.migrate(f.fromPublication(first))
				h.serve()
				if power {
					h.powerFails()
					h.serve()
				}
				h.finish()
				runs++
			}
		}
		if t.Failed() {
			break
		}
	}
	t.Logf("%d changes, the publication from %d; %d runs", len(ops), from, runs)
}

// TestRerunAfterALostFsync_4162: an fsync of a directory fails in the publication, and what it had to
// write is lost, though every listing shows it. The rerun dies in any of its changes, the system
// writes on its own what it still has to write, and the power fails. The rerun took the name <dir>,
// the only one that the original had on the disk, for the store; and it removed the old mark, the
// only one that the staging store had there, before it made the new one.
func TestRerunAfterALostFsync_4162(t *testing.T) {
	env := testfw.Begin(t)
	ops, from := changes4093(t, env)
	lost := 0
	for n := max(from, 1); n <= int64(len(ops)) && !t.Failed(); n++ {
		if op := ops[n-1]; op.Kind != faultfs.KindSyncDir {
			continue
		}
		lost++
		for k, reached := int64(1), true; reached && !t.Failed(); k++ {
			h := newHost4093(t, env)
			h.d.ForbidOutcomes() // the changes of names happen in their order, and whole
			if err := h.migrate(fault4093{n: n, after: -1, fsync: true}.fromPublication(from)); err == nil {
				t.Fatalf("no failure of the fsync %d\n%s", n, strings.Join(h.history, "\n"))
			}
			reached = errors.Is(h.migrate(fault4093{n: k}), errDied4093)
			if err := errors.Join(h.d.DirSync(dir4093), h.d.DirSync(dir4093+StagingSuffix), h.d.DirSync("/sim")); err != nil {
				t.Fatal(err)
			}
			h.powerFails()
			h.finish()
		}
	}
	if lost < 3 && !t.Failed() {
		t.Errorf("the publication does %d fsyncs of a directory, want that of the mark and one after each rename", lost)
	}
}

// TestPublicationWithManyFaults interrupts the reruns too.
func TestPublicationWithManyFaults(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	ops, from := changes4093(t, env)
	n := 60
	if testfw.Layer() != testfw.Short {
		n = 800
	}
	moved := 0
	defer func() { t.Logf("%d sequences; remains of a staging directory were moved away in %d", n, moved) }()
	for range n {
		h := newHost4093(t, env)
		at := max(from-2, 1)
		for i := range 2 + r.IntN(4) {
			f := fault4093{n: 1 + r.Int64N(12), after: r.Int64N(4) - 1, fsync: r.IntN(3) > 0}
			if i == 0 && r.IntN(4) > 0 { // most first runs reach the publication
				f.n = at + r.Int64N(int64(len(ops))-at+1)
			}
			_ = h.migrate(f)
			if r.IntN(2) == 0 {
				h.serve()
			}
			if r.IntN(3) == 0 {
				h.powerFails()
			}
		}
		h.finish()
		moved += h.moved
		if t.Failed() {
			return
		}
	}
}
