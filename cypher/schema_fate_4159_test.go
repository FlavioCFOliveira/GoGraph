package cypher_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/value"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

func sfRun(ctx context.Context, e *cypher.Engine, q string) error {
	return failed4147(e.RunInTx(ctx, q, nil))
}

// sfState is the state of definition name: "" when absent.
func sfState(t *testing.T, o *store.Opened[string, float64], name string) string {
	t.Helper()
	for def, err := range o.Paged().Components().Schema.All(context.Background()) {
		if err != nil {
			return "ERR " + err.Error()
		}
		if def.Name == name {
			return fmt.Sprintf("state%d", def.State)
		}
	}
	return ""
}

var sfOnline = fmt.Sprintf("state%d", record.SchemaOnline)

func sfFate(err error) string {
	switch {
	case err == nil:
		return "nil"
	case errors.Is(err, cypher.ErrCommitted):
		return "committed"
	case errors.Is(err, cypher.ErrCommitUnknown):
		return "unknown"
	}
	return "nothing"
}

type sfStmt struct {
	name, setup, q string
	drop           bool
}

var sfStmts = []sfStmt{
	{"unique", "", "CREATE CONSTRAINT x FOR (n:R) REQUIRE n.p IS UNIQUE", false},
	{"notnull", "", "CREATE CONSTRAINT x FOR (n:R) REQUIRE n.p IS NOT NULL", false},
	{"index", "", "CREATE INDEX x FOR (n:R) ON (n.p)", false},
	{"lookup", "", "CREATE LOOKUP INDEX x FOR ()-[r]-() ON EACH type(r)", false},
	{"dropconstraint", "CREATE CONSTRAINT x FOR (n:R) REQUIRE n.p IS UNIQUE", "DROP CONSTRAINT x", true},
	{"dropindex", "CREATE INDEX x FOR (n:R) ON (n.p)", "DROP INDEX x", true},
}

// TestSchemaFates_4159: every fault after every commit of every schema statement; the answer is compared with
// the live store and with the next open.
func TestSchemaFates_4159(t *testing.T) {
	quietLogs(t)
	env := testfw.Begin(t)
	const dir = "/r/store"
	for _, s := range sfStmts {
		for _, mode := range []string{"syncfault", "cancel", "stop", "cancel+stop", "panic"} {
			for _, at := range []string{"durable", "publish"} {
				if mode == "syncfault" && at == "durable" {
					continue
				}
				for k := 0; ; k++ {
					if k == 0 && mode != "syncfault" {
						continue
					}
					d := simdisk.NewDisk(env.Rand().Uint64(), 0)
					if err := errors.Join(d.MkdirAll("/r", 0), d.DirSync("/")); err != nil {
						t.Fatal(err)
					}
					var left atomic.Int64
					var o *store.Opened[string, float64]
					var cancel context.CancelFunc
					fired := false
					act := func() {
						fired = true
						switch mode {
						case "syncfault":
							d.ArmSyncFaultForPath(dir + "/wal.d/0000000000000001.wal")
						case "cancel":
							cancel()
						case "stop":
							_ = o.Paged().Components().Pager.Fail(errors.New("injected"))
						case "cancel+stop":
							cancel()
							_ = o.Paged().Components().Pager.Fail(errors.New("injected"))
						case "panic":
							panic("a metrics backend of the host")
						}
					}
					hook := func(p string) func(uint64, uint64) {
						return func(uint64, uint64) {
							if p == at && left.Load() > 0 && left.Add(-1) == 0 {
								act()
							}
						}
					}
					open := func() (*store.Opened[string, float64], *cypher.Engine) {
						o, err := store.OpenPagedCtx(t.Context(), dir, portDOptions(), &paged.Options{FS: d.PageFS(), WALFS: d.WALFS(),
							CommitHooks: &commithold.Hooks{AfterDurable: hook("durable"), AfterPublish: hook("publish")}})
						if err != nil {
							t.Fatal(err)
						}
						return o, cypher.NewEngineWithOpened(o)
					}
					var eng *cypher.Engine
					o, eng = open()
					// tokens and key ranges exist beforehand
					if err := errors.Join(sfRun(t.Context(), eng, "CREATE (:R {p: 1})-[:T]->(:R {p: 2})")); err != nil {
						t.Fatal(err)
					}
					if s.setup != "" {
						if err := sfRun(t.Context(), eng, s.setup); err != nil {
							t.Fatal(err)
						}
					}
					var ctx context.Context
					ctx, cancel = context.WithCancel(t.Context())
					if k == 0 {
						act()
					} else {
						left.Store(int64(k))
					}
					err := sfRun(ctx, eng, s.q)
					cancel()
					left.Store(0)
					id := fmt.Sprintf("%s/%s/%s/%d", s.name, mode, at, k)
					live := sfState(t, o, "x")
					retry := ""
					if mode == "panic" && !s.drop {
						retry = fmt.Sprintf(" | IF NOT EXISTS after it: %v", sfRun(t.Context(), eng, strings.Replace(s.q, " x ", " x IF NOT EXISTS ", 1)))
					}
					_ = o.Close()
					o, eng = open()
					after := sfState(t, o, "x")
					dup := ""
					if s.name == "unique" {
						dup = fmt.Sprintf(" equal value refused=%v", sfRun(t.Context(), eng, "CREATE (:R {p: 1})") != nil)
					}
					_ = o.Close()
					applied := after == sfOnline
					if s.drop {
						applied = after == ""
					}
					fate := sfFate(err)
					bad := (fate == "nil" || fate == "committed") && !applied || fate == "nothing" && applied
					line := fmt.Sprintf("%s: fate=%s code=%s live=%q reopened=%q%s%s | %v", id, fate, server.FailureCode(err), live, after, dup, retry, err)
					if bad {
						t.Errorf("UNTRUE %s", line)
					} else {
						t.Log(line)
					}
					if !fired || (mode == "syncfault" && err == nil) {
						break
					}
				}
			}
		}
	}
}

// TestSchemaContextEndsAtEachLook_4159: the context ends at each look of each statement.
func TestSchemaContextEndsAtEachLook_4159(t *testing.T) {
	quietLogs(t)
	testfw.Begin(t)
	for _, s := range sfStmts {
		o, eng, closeStore := openPanicStore(t, &paged.Options{})
		if err := sfRun(t.Context(), eng, "CREATE (:R {p: 1})"); err != nil {
			t.Fatal(err)
		}
		if s.setup != "" {
			if err := sfRun(t.Context(), eng, s.setup); err != nil {
				t.Fatal(err)
			}
		}
		before := sfState(t, o, "x")
		looks := int64(0)
		for ; looks < 5000; looks++ {
			ctx := &endsAtLook{Context: t.Context(), done: make(chan struct{})}
			ctx.left.Store(looks)
			err := sfRun(ctx, eng, s.q)
			now := sfState(t, o, "x")
			if err == nil {
				if (now == sfOnline) == s.drop {
					t.Errorf("UNTRUE %s look %d: success, state %q", s.name, looks, now)
				}
				break
			}
			if now != before || sfFate(err) != "nothing" || !errors.Is(err, context.Canceled) {
				t.Errorf("UNTRUE %s look %d: %v, state %q", s.name, looks, err, now)
				break
			}
		}
		t.Logf("%s: succeeds at look %d", s.name, looks)
		closeStore()
	}
}

// TestIfNotExistsWaitsForTheOtherEngine_4159: IF NOT EXISTS while the CREATE of another engine over the same store checks data that breaks the rule.
func TestIfNotExistsWaitsForTheOtherEngine_4159(t *testing.T) {
	quietLogs(t)
	testfw.Begin(t)
	ctx := t.Context()
	o, a, closeStore := openPanicStore(t, &paged.Options{})
	defer closeStore()
	b := cypher.NewEngineWithOpened(o)
	if err := errors.Join(sfRun(ctx, a, "CREATE (:R {p: 1})"), sfRun(ctx, a, "CREATE (:R {p: 1})")); err != nil {
		t.Fatal(err)
	}
	holder, err := o.Paged().Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	from := o.Paged().SchemaGeneration()
	done := make(chan error, 1)
	const q = "CREATE CONSTRAINT x IF NOT EXISTS FOR (n:R) REQUIRE n.p IS UNIQUE"
	go func() { done <- sfRun(ctx, a, q) }()
	for end := time.Now().Add(20 * time.Second); o.Paged().SchemaGeneration() < from+2; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no build")
		}
	}
	other := make(chan error, 1)
	go func() { other <- sfRun(ctx, b, q) }()
	select {
	case err := <-other: // before the first one has ended
		other <- err
	case <-time.After(100 * time.Millisecond):
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	aerr, berr := <-done, <-other
	if st := sfState(t, o, "x"); berr == nil && st != sfOnline {
		t.Errorf("UNTRUE second engine: success; first: %v; state now %q; equal value accepted: %v", aerr, st, sfRun(ctx, b, "CREATE (:R {p: 1})") == nil)
	} else {
		t.Logf("b=%v a=%v state=%q", berr, aerr, st)
	}
}

// TestIfNotExistsAfterAFailedCreate_4159: one engine; a cancelled CREATE could not drop its definition (rings full); the same with IF NOT EXISTS.
func TestIfNotExistsAfterAFailedCreate_4159(t *testing.T) {
	quietLogs(t)
	testfw.Begin(t)
	ctx := t.Context()
	o, e, closeStore := openPanicStore(t, &paged.Options{Streams: 1})
	defer closeStore()
	pg := o.Paged()
	if err := sfRun(ctx, e, "CREATE (:R {p: 1})"); err != nil {
		t.Fatal(err)
	}
	holder, err := pg.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	from := pg.SchemaGeneration()
	done := make(chan error, 1)
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	const q = "CREATE CONSTRAINT x IF NOT EXISTS FOR (n:R) REQUIRE n.p IS UNIQUE"
	go func() { done <- sfRun(cctx, e, q) }()
	for end := time.Now().Add(20 * time.Second); pg.SchemaGeneration() < from+2; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no build")
		}
	}
	var id uint64
	if err := pg.Update(ctx, func(tx *paged.Tx[string, float64]) (err error) { id, err = tx.CreateNode(ctx, nil, nil); return err }); err != nil {
		t.Fatal(err)
	}
	var refused error
	for n := 0; refused == nil; n++ {
		refused = pg.Update(ctx, func(tx *paged.Tx[string, float64]) error {
			return tx.SetNodeProperty(ctx, id, "q", value.Int64Value(int64(n)))
		})
	}
	cancel()
	first := <-done
	left := sfState(t, o, "x")
	second := sfRun(ctx, e, q)
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); pg.Health() != nil && time.Now().Before(end); {
		time.Sleep(time.Millisecond)
	}
	other := sfRun(ctx, e, "CREATE INDEX other FOR (n:Z) ON (n.z)")
	st := sfState(t, o, "x")
	if second == nil && st != sfOnline {
		t.Errorf("UNTRUE refused by %v; first: %v (fate %s, left %q); second: success; other: %v; state now %q; equal value accepted: %v", refused, first, sfFate(first), left, other, st, sfRun(ctx, e, "CREATE (:R {p: 1})") == nil)
	} else {
		t.Logf("first=%v left=%q second=%v state=%q", first, left, second, st)
	}
}

// TestIfNotExistsOfAnotherRule_4159: a relationship constraint of the Go API has the name, or the property
// has a constraint for another type.
func TestIfNotExistsOfAnotherRule_4159(t *testing.T) {
	quietLogs(t)
	testfw.Begin(t)
	ctx := t.Context()
	o, e, closeStore := openPanicStore(t, &paged.Options{})
	defer closeStore()
	if _, err := o.Paged().CreateConstraint(ctx, paged.ConstraintSpec{Name: "x", Token: "T", PropKey: "w", Entity: record.SchemaRelationships, Kind: index.ConstraintNotNull}); err != nil {
		t.Fatal(err)
	}
	err := sfRun(ctx, e, "CREATE CONSTRAINT x IF NOT EXISTS FOR (n:R) REQUIRE n.p IS UNIQUE")
	dup := errors.Join(sfRun(ctx, e, "CREATE (:R {p: 1})"), sfRun(ctx, e, "CREATE (:R {p: 1})"))
	t.Logf("answer %v; equal values: %v", err, dup)
	if err == nil && dup == nil {
		t.Error("UNTRUE success, and no rule on (:R).p")
	}
	if err := sfRun(ctx, e, "CREATE CONSTRAINT y IF NOT EXISTS FOR (n:Q) REQUIRE n.p IS :: STRING"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"y", "z"} {
		if err := sfRun(ctx, e, "CREATE CONSTRAINT "+name+" IF NOT EXISTS FOR (n:Q) REQUIRE n.p IS :: STRING"); err != nil {
			t.Errorf("%s, the same type: %v", name, err)
		}
		if err := sfRun(ctx, e, "CREATE CONSTRAINT "+name+" IF NOT EXISTS FOR (n:Q) REQUIRE n.p IS :: INTEGER"); err == nil {
			t.Errorf("UNTRUE %s: success for INTEGER, and the rule is STRING", name)
		}
	}
}

// sfDeadFS is a log file system that goes read-only, as ext4 does after an I/O error: once armed, fsync,
// truncate and write fail. What was written before can still be read.
type sfDeadFS struct {
	simdisk.WALFS
	dead *atomic.Bool
}

type sfDeadFile struct {
	*simdisk.FileHandle
	dead *atomic.Bool
}

var errSfDead = errors.New("read-only file system")

func (s sfDeadFS) OpenFile(path string, flag int) (wal.WALFile, error) {
	f, err := s.WALFS.OpenFile(path, flag)
	if err != nil {
		return nil, err
	}
	return &sfDeadFile{f.(*simdisk.FileHandle), s.dead}, nil
}

func (f *sfDeadFile) Sync() error {
	if f.dead.Load() {
		return errSfDead
	}
	return f.FileHandle.Sync()
}

func (f *sfDeadFile) Truncate(n int64) error {
	if f.dead.Load() {
		return errSfDead
	}
	return f.FileHandle.Truncate(n)
}

// TestSchemaFatesOnADeadLog_4159: the fsync of each commit of each schema statement fails and the log cannot be cut either; the process starts again.
func TestSchemaFatesOnADeadLog_4159(t *testing.T) {
	quietLogs(t)
	env := testfw.Begin(t)
	const dir = "/r/store"
	for _, s := range sfStmts {
		for k := 0; k < 6; k++ {
			d := simdisk.NewDisk(env.Rand().Uint64(), 0)
			if err := errors.Join(d.MkdirAll("/r", 0), d.DirSync("/")); err != nil {
				t.Fatal(err)
			}
			var left atomic.Int64
			var dead atomic.Bool
			open := func() (*store.Opened[string, float64], *cypher.Engine) {
				o, err := store.OpenPagedCtx(t.Context(), dir, portDOptions(), &paged.Options{FS: d.PageFS(), WALFS: sfDeadFS{d.WALFS(), &dead},
					CommitHooks: &commithold.Hooks{AfterPublish: func(uint64, uint64) {
						if left.Load() > 0 && left.Add(-1) == 0 {
							dead.Store(true)
						}
					}}})
				if err != nil {
					t.Fatal(err)
				}
				return o, cypher.NewEngineWithOpened(o)
			}
			o, eng := open()
			if err := sfRun(t.Context(), eng, "CREATE (:R {p: 1})"); err != nil {
				t.Fatal(err)
			}
			if s.setup != "" {
				if err := sfRun(t.Context(), eng, s.setup); err != nil {
					t.Fatal(err)
				}
			}
			if k == 0 {
				dead.Store(true)
			} else {
				left.Store(int64(k))
			}
			err := sfRun(t.Context(), eng, s.q)
			_ = o.Close()
			dead.Store(false)
			left.Store(0)
			o, eng = open()
			after := sfState(t, o, "x")
			dup := sfRun(t.Context(), eng, "CREATE (:R {p: 1})")
			_ = o.Close()
			applied := (after == sfOnline) != s.drop
			line := fmt.Sprintf("%s/%d: fate=%s code=%s reopened=%q equal value: %v | %v", s.name, k, sfFate(err), server.FailureCode(err), after, dup, err)
			if sfFate(err) == "nothing" && applied || sfFate(err) == "nil" && !applied {
				t.Errorf("UNTRUE %s", line)
			} else {
				t.Log(line)
			}
			if err == nil {
				break
			}
		}
	}
}
