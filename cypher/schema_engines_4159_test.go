package cypher_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/neo4j/neo4j-go-driver/v5/neo4j"

	"github.com/FlavioCFOliveira/GoGraph/bolt/server"
	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/exec"
	graphindex "github.com/FlavioCFOliveira/GoGraph/graph/index"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/internal/commithold"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/simdisk"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/index"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
)

func srDefs(t *testing.T, o *store.Opened[string, float64], name string) (n int, all string) {
	t.Helper()
	for def, err := range o.Paged().Components().Schema.All(context.Background()) {
		if err != nil {
			t.Fatal(err)
		}
		if def.Name == name {
			n++
			all += fmt.Sprintf("{id %d token %d state %d} ", def.ID, def.TokenID, def.State)
		}
	}
	return n, all
}

// TestTwoEnginesCreateOneName_4159: two engines create the same name at the same time.
func TestTwoEnginesCreateOneName_4159(t *testing.T) {
	quietLogs(t)
	testfw.Begin(t)
	ctx := t.Context()
	for _, v := range []struct{ name, qa, qb string }{
		{"same rule, IF NOT EXISTS", "CREATE CONSTRAINT x IF NOT EXISTS FOR (n:R) REQUIRE n.p IS UNIQUE", "CREATE CONSTRAINT x IF NOT EXISTS FOR (n:R) REQUIRE n.p IS UNIQUE"},
		{"same rule, plain", "CREATE CONSTRAINT x FOR (n:R) REQUIRE n.p IS UNIQUE", "CREATE CONSTRAINT x FOR (n:R) REQUIRE n.p IS UNIQUE"},
		{"other rule, plain", "CREATE CONSTRAINT x FOR (n:R) REQUIRE n.p IS UNIQUE", "CREATE CONSTRAINT x FOR (n:S) REQUIRE n.p IS UNIQUE"},
		{"index", "CREATE INDEX x IF NOT EXISTS FOR (n:R) ON (n.p)", "CREATE INDEX x IF NOT EXISTS FOR (n:R) ON (n.p)"},
	} {
		t.Run(v.name, func(t *testing.T) {
			o, a, closeStore := openPanicStore(t, &paged.Options{})
			defer closeStore()
			b := cypher.NewEngineWithOpened(o)
			if err := errors.Join(sfRun(ctx, a, "CREATE (:R {p: 1})"), sfRun(ctx, a, "CREATE (:S {p: 1})")); err != nil {
				t.Fatal(err)
			}
			drop := "DROP CONSTRAINT x"
			if v.name == "index" {
				drop = "DROP INDEX x"
			}
			doubles := 0
			for range 60 {
				var ea, eb error
				var wg sync.WaitGroup
				wg.Add(2)
				go func() { defer wg.Done(); ea = sfRun(ctx, a, v.qa) }()
				go func() { defer wg.Done(); eb = sfRun(ctx, b, v.qb) }()
				wg.Wait()
				n, all := srDefs(t, o, "x")
				if n > 1 {
					doubles++
					if doubles == 1 {
						derr := sfRun(ctx, a, drop)
						left, _ := srDefs(t, o, "x")
						t.Errorf("TWO definitions named x: a=%v b=%v %s; after a successful DROP (%v): %d left; equal value in R refused: %v", ea, eb, all, derr, left, sfRun(ctx, b, "CREATE (:R {p: 1})") != nil)
					}
				} else if n == 0 || ea != nil && eb != nil {
					t.Errorf("a=%v b=%v %s", ea, eb, all)
				}
				for range 4 {
					if n, _ := srDefs(t, o, "x"); n == 0 {
						break
					}
					if err := sfRun(ctx, a, drop); err != nil {
						t.Errorf("drop: %v", err)
					}
				}
			}
			t.Logf("%d of 60 rounds left two definitions", doubles)
		})
	}
}

// TestTwoEnginesCreateCrossedNames_4159: crossed names from two engines never block one another for ever.
func TestTwoEnginesCreateCrossedNames_4159(t *testing.T) {
	quietLogs(t)
	testfw.Begin(t)
	o, a, closeStore := openPanicStore(t, &paged.Options{})
	defer closeStore()
	b := cypher.NewEngineWithOpened(o)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	for range 40 {
		var wg sync.WaitGroup
		for i, e := range []*cypher.Engine{a, b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				names := []string{"x", "y"}
				for j := range names {
					if err := sfRun(ctx, e, "CREATE CONSTRAINT "+names[(i+j)%2]+" IF NOT EXISTS FOR (n:"+names[(i+j)%2]+") REQUIRE n.p IS UNIQUE"); err != nil {
						t.Errorf("%d: %v", i, err)
					}
				}
				for j := range names {
					_ = sfRun(ctx, e, "DROP CONSTRAINT "+names[(i+j)%2]+" IF EXISTS")
				}
			}()
		}
		wg.Wait()
	}
}

func srAbandon(t *testing.T, o *store.Opened[string, float64]) {
	t.Helper()
	ctx := t.Context()
	pg := o.Paged()
	l, err := pg.Tokens().Create(ctx, record.TokenLabel, "R")
	if err != nil {
		t.Fatal(err)
	}
	p, err := pg.Tokens().Create(ctx, record.TokenPropKey, "p")
	if err != nil {
		t.Fatal(err)
	}
	if err := pg.Update(ctx, func(tx *paged.Tx[string, float64]) error {
		_, err := tx.CreateSchema(ctx, record.SchemaDef{Name: "x", Kind: record.SchemaIndex, Entity: record.SchemaNodes, SubKind: 2, State: record.SchemaPopulating, TokenID: l, PropKeyID: p})
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

// TestCreateWaitEndsWithTheStore_4159: a CREATE waits for a definition that nobody finishes; the store that stops or closes, a drop
// and the context end the wait.
func TestCreateWaitEndsWithTheStore_4159(t *testing.T) {
	quietLogs(t)
	env := testfw.Begin(t)
	for _, how := range []string{"store close", "pager stops", "log fails", "drop by the other engine", "context"} {
		t.Run(how, func(t *testing.T) {
			const dir = "/r/store"
			d := simdisk.NewDisk(env.Rand().Uint64(), 0)
			if err := errors.Join(d.MkdirAll("/r", 0), d.DirSync("/")); err != nil {
				t.Fatal(err)
			}
			var dead atomic.Bool
			o, err := store.OpenPagedCtx(t.Context(), dir, portDOptions(), &paged.Options{FS: d.PageFS(), WALFS: sfDeadFS{d.WALFS(), &dead}})
			if err != nil {
				t.Fatal(err)
			}
			a, b := cypher.NewEngineWithOpened(o), cypher.NewEngineWithOpened(o)
			if err := sfRun(t.Context(), a, "CREATE (:R {p: 1})"); err != nil {
				t.Fatal(err)
			}
			srAbandon(t, o)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- sfRun(ctx, b, "CREATE INDEX x IF NOT EXISTS FOR (n:R) ON (n.p)") }()
			time.Sleep(200 * time.Millisecond)
			closing := make(chan error, 1)
			switch how {
			case "store close":
				go func() { closing <- o.Close() }()
			case "pager stops":
				_ = o.Paged().Components().Pager.Fail(errors.New("injected"))
			case "log fails":
				dead.Store(true)
				t.Logf("a write: %v", sfRun(t.Context(), a, "CREATE (:R {p: 2})"))
			case "drop by the other engine":
				t.Logf("drop: %v", sfRun(t.Context(), a, "DROP INDEX x"))
			case "context":
				cancel()
			}
			select {
			case err := <-done:
				t.Logf("ENDED: %s fate %s: %v", how, sfFate(err), err)
			case <-time.After(4 * time.Second):
				t.Errorf("STILL WAITS 4 s after: %s", how)
				select {
				case err := <-closing:
					t.Logf("the close had returned %v", err)
				default:
				}
				cancel()
				t.Logf("after its context: %v", <-done)
			}
			dead.Store(false)
			_ = a.Close()
			_ = b.Close()
			_ = o.Close()
		})
	}
}

// TestSchemaFateWhenPublishFails_4159: the publication of a commit fails, since an invariant is broken from outside.
func TestSchemaFateWhenPublishFails_4159(t *testing.T) {
	quietLogs(t)
	env := testfw.Begin(t)
	const dir = "/r/store"
	for _, s := range sfStmts[:3] {
		for k := int64(1); k <= 4; k++ {
			d := simdisk.NewDisk(env.Rand().Uint64(), 0)
			if err := errors.Join(d.MkdirAll("/r", 0), d.DirSync("/")); err != nil {
				t.Fatal(err)
			}
			var left atomic.Int64
			var o *store.Opened[string, float64]
			open := func() (*store.Opened[string, float64], *cypher.Engine) {
				o, err := store.OpenPagedCtx(t.Context(), dir, portDOptions(), &paged.Options{FS: d.PageFS(), WALFS: d.WALFS(),
					CommitHooks: &commithold.Hooks{AfterDurable: func(txid, ts uint64) {
						if left.Load() > 0 && left.Add(-1) == 0 {
							_ = o.Paged().Components().Status.Commit(txid, ts) // so that of the commit fails
						}
					}}})
				if err != nil {
					t.Fatal(err)
				}
				return o, cypher.NewEngineWithOpened(o)
			}
			var eng *cypher.Engine
			o, eng = open()
			if err := sfRun(t.Context(), eng, "CREATE (:R {p: 1})"); err != nil {
				t.Fatal(err)
			}
			left.Store(k)
			err := sfRun(t.Context(), eng, s.q)
			left.Store(0)
			later := sfRun(t.Context(), eng, "CREATE (:Z)")
			cctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = o.CloseCtx(cctx)
			cancel()
			o, eng = open()
			after := sfState(t, o, "x")
			_ = eng.Close()
			_ = o.Close()
			line := fmt.Sprintf("%s/%d: fate=%s reopened=%q later statement fate=%s | %v", s.name, k, sfFate(err), after, sfFate(later), err)
			if f := sfFate(err); (f == "nil" || f == "committed") && after != sfOnline || f == "nothing" && after == sfOnline || later != nil && sfFate(later) != "nothing" {
				t.Errorf("UNTRUE %s", line)
			} else {
				t.Log(line)
			}
		}
	}
}

// TestNamesOfIndexAndConstraint_4159: names shared by an index and a constraint, and an index of another shape.
func TestNamesOfIndexAndConstraint_4159(t *testing.T) {
	quietLogs(t)
	testfw.Begin(t)
	ctx := t.Context()
	o, a, closeStore := openPanicStore(t, &paged.Options{})
	defer closeStore()
	b := cypher.NewEngineWithOpened(o)
	step := func(e *cypher.Engine, q string) {
		err := sfRun(ctx, e, q)
		_, all := srDefs(t, o, "x")
		t.Logf("%-75s -> %v  [%s]", q, err, all)
	}
	step(a, "CREATE INDEX x FOR (n:R) ON (n.p)")
	step(b, "CREATE INDEX x IF NOT EXISTS FOR (n:S) ON (n.q)")
	step(b, "CREATE INDEX x IF NOT EXISTS FOR (n:R) ON (n.p) OPTIONS {indexType: 'btree'}")
	step(b, "CREATE CONSTRAINT x FOR (n:R) REQUIRE n.p IS UNIQUE")
	step(a, "CREATE CONSTRAINT x IF NOT EXISTS FOR (n:R) REQUIRE n.p IS UNIQUE")
	step(a, "CREATE CONSTRAINT x IF NOT EXISTS FOR (n:S) REQUIRE n.p IS UNIQUE")
	step(a, "DROP INDEX x")
	if err := errors.Join(sfRun(ctx, a, "CREATE (:R {p: 1})")); err != nil {
		t.Fatal(err)
	}
	if sfRun(ctx, b, "CREATE (:R {p: 1})") == nil {
		t.Error("UNTRUE the constraint x went with the index x")
	}
	step(b, "DROP CONSTRAINT x")
	if err := sfRun(ctx, a, "CREATE (:R {p: 1})"); err != nil {
		t.Errorf("UNTRUE after DROP: %v", err)
	}
	step(a, "CREATE CONSTRAINT x IF NOT EXISTS FOR (n:R) REQUIRE n.q IS :: STRING")
	step(b, "CREATE CONSTRAINT x IF NOT EXISTS FOR (n:R) REQUIRE n.q IS :: INTEGER")
	step(b, "CREATE CONSTRAINT x IF NOT EXISTS FOR (n:R) REQUIRE n.q IS NOT NULL")
	step(b, "CREATE CONSTRAINT x IF NOT EXISTS FOR (n:R) REQUIRE n.q IS :: STRING")
	step(b, "CREATE CONSTRAINT w IF NOT EXISTS FOR (n:R) REQUIRE n.q IS :: STRING")
	// a definition of the Go API with the rule of another name
	if _, err := o.Paged().CreateConstraint(ctx, paged.ConstraintSpec{Name: "g", Token: "R", PropKey: "q", TypeText: "INTEGER", Entity: record.SchemaNodes, Kind: index.ConstraintPropertyType}); err != nil {
		t.Logf("Go API, second type: %v", err)
	}
	for _, n := range []string{"g", "x", "v"} {
		for _, ty := range []string{"STRING", "INTEGER"} {
			step(a, "CREATE CONSTRAINT "+n+" IF NOT EXISTS FOR (n:R) REQUIRE n.q IS :: "+ty)
		}
	}
	t.Logf("write 1: %v; write 's': %v", sfRun(ctx, a, "CREATE (:R {q: 1})"), sfRun(ctx, a, "CREATE (:R {q: 's'})"))
}

// TestSchemaFatesOverBolt_4159: a live Bolt connection with the Go driver.
func TestSchemaFatesOverBolt_4159(t *testing.T) {
	quietLogs(t)
	env := testfw.Begin(t)
	const dir = "/r/store"
	const q = "CREATE CONSTRAINT x IF NOT EXISTS FOR (n:R) REQUIRE n.p IS UNIQUE"
	run := func(t *testing.T, how string, last int64) {
		d := simdisk.NewDisk(env.Rand().Uint64(), 0)
		if err := errors.Join(d.MkdirAll("/r", 0), d.DirSync("/")); err != nil {
			t.Fatal(err)
		}
		var left, commits atomic.Int64
		var dead atomic.Bool
		o, err := store.OpenPagedCtx(t.Context(), dir, portDOptions(), &paged.Options{FS: d.PageFS(), WALFS: sfDeadFS{d.WALFS(), &dead},
			CommitHooks: &commithold.Hooks{AfterPublish: func(uint64, uint64) {
				commits.Add(1)
				if left.Load() > 0 && left.Add(-1) == 0 {
					dead.Store(true)
				}
			}}})
		if err != nil {
			t.Fatal(err)
		}
		eng := cypher.NewEngineWithOpened(o)
		if err := sfRun(t.Context(), eng, "CREATE (:R {p: 1})"); err != nil {
			t.Fatal(err)
		}
		srv, err := server.NewServer(eng, server.Options{Auth: server.BasicAuthHandler{Validate: server.ConstantTimeValidate("neo4j", "pw")}, Logger: slog.New(slog.DiscardHandler)})
		if err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		sctx, stop := context.WithCancel(context.Background())
		served := make(chan error, 1)
		go func() { served <- srv.Serve(sctx, ln) }()
		drv, err := neo4j.NewDriverWithContext("bolt://"+ln.Addr().String(), neo4j.BasicAuth("neo4j", "pw", ""))
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		sess := drv.NewSession(ctx, neo4j.SessionConfig{})
		exec := func(q string, cfg ...func(*neo4j.TransactionConfig)) error {
			r, err := sess.Run(ctx, q, nil, cfg...)
			if err != nil {
				return err
			}
			_, err = r.Consume(ctx)
			return err
		}
		switch how {
		case "dead log":
			left.Store(last)
			before := commits.Load()
			err := exec(q)
			t.Logf("last=%d: %v | retryable=%v | commits %d", last, err, neo4j.IsRetryable(err), commits.Load()-before)
			if last == 3 && (err == nil || neo4j.IsRetryable(err)) {
				t.Errorf("UNTRUE the driver may repeat it: %v", err)
			}
			err = exec("CREATE (:Z)")
			t.Logf("next statement: %v | retryable=%v", err, neo4j.IsRetryable(err))
		case "names":
			if _, err := o.Paged().CreateConstraint(ctx, paged.ConstraintSpec{Name: "x", Token: "T", PropKey: "w", Entity: record.SchemaRelationships, Kind: index.ConstraintNotNull}); err != nil {
				t.Fatal(err)
			}
			err := exec(q)
			t.Logf("another rule: %v | retryable=%v", err, neo4j.IsRetryable(err))
			if err == nil {
				t.Error("UNTRUE success")
			}
		case "wait":
			srAbandon(t, o)
			start := time.Now()
			err := exec("CREATE INDEX x IF NOT EXISTS FOR (n:R) ON (n.p)", neo4j.WithTxTimeout(500*time.Millisecond))
			t.Logf("after %v: %v | retryable=%v", time.Since(start).Round(100*time.Millisecond), err, neo4j.IsRetryable(err))
			if err == nil {
				t.Error("UNTRUE success")
			}
		}
		cl, c2 := context.WithTimeout(context.Background(), 5*time.Second)
		defer c2()
		_ = sess.Close(cl)
		_ = drv.Close(cl)
		stop()
		select {
		case err := <-served:
			t.Logf("Serve: %v", err)
		case <-time.After(20 * time.Second):
			t.Error("Serve does not end")
		}
		dead.Store(false)
		_ = eng.Close()
		_ = o.Close()
	}
	for last := int64(1); last <= 3; last++ {
		run(t, "dead log", last)
	}
	run(t, "names", 0)
	run(t, "wait", 0)
}

// TestStatisticsRefreshTellsNoFate_4159: the refresh of the statistics, ended at each look, and with a log that dies.
func TestStatisticsRefreshTellsNoFate_4159(t *testing.T) {
	quietLogs(t)
	env := testfw.Begin(t)
	const dir = "/r/store"
	d := simdisk.NewDisk(env.Rand().Uint64(), 0)
	if err := errors.Join(d.MkdirAll("/r", 0), d.DirSync("/")); err != nil {
		t.Fatal(err)
	}
	var dead atomic.Bool
	open := func() (*store.Opened[string, float64], *cypher.Engine) {
		o, err := store.OpenPagedCtx(t.Context(), dir, portDOptions(), &paged.Options{FS: d.PageFS(), WALFS: sfDeadFS{d.WALFS(), &dead}})
		if err != nil {
			t.Fatal(err)
		}
		return o, cypher.NewEngineWithOpened(o)
	}
	o, eng := open()
	for i := range 20 {
		if err := sfRun(t.Context(), eng, fmt.Sprintf("CREATE (:X {p: %d})", i)); err != nil {
			t.Fatal(err)
		}
	}
	looks := int64(0)
	for ; ; looks++ {
		ctx := &endsAtLook{Context: t.Context(), done: make(chan struct{})}
		ctx.left.Store(looks)
		err := eng.RefreshStatistics(ctx)
		if n := count4147(t, eng); n != 20 {
			t.Fatalf("look %d: %d nodes", looks, n)
		}
		if err == nil || looks > 3000 {
			break
		}
		if sfFate(err) != "nothing" {
			t.Errorf("look %d: %v", looks, err)
		}
	}
	t.Logf("succeeds at look %d", looks)
	dead.Store(true)
	err := eng.RefreshStatistics(t.Context())
	t.Logf("dead log: fate %s: %v", sfFate(err), err)
	werr := sfRun(t.Context(), eng, "CREATE (:X)")
	t.Logf("a write after it: fate %s: %v", sfFate(werr), werr)
	if werr == nil || err == nil {
		t.Error("no refusal")
	}
	_ = eng.Close()
	_ = o.Close()
	dead.Store(false)
	o, eng = open()
	if n := count4147(t, eng); n != 20 {
		t.Errorf("%d nodes", n)
	}
	if err := errors.Join(eng.RefreshStatistics(t.Context()), eng.Close(), o.Close()); err != nil {
		t.Error(err)
	}
}

// TestSchemaStatementsUnderLoad_4159: a success is in force until its own DROP, whatever other statements fail and drop.
func TestSchemaStatementsUnderLoad_4159(t *testing.T) {
	quietLogs(t)
	env := testfw.Begin(t)
	o, a, closeStore := openPanicStore(t, &paged.Options{Streams: 4})
	defer closeStore()
	b := cypher.NewEngineWithOpened(o)
	engines := []*cypher.Engine{a, b}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	end := time.Now().Add(3 * time.Second)
	var wg sync.WaitGroup
	var ok, failed, falseOnes atomic.Int64
	worker := func(f func(r *rand.Rand, i int)) {
		wg.Add(1)
		r := env.Fork()
		go func() {
			defer wg.Done()
			for i := 0; time.Now().Before(end); i++ {
				f(r, i)
			}
		}()
	}
	for w := range 4 {
		worker(func(r *rand.Rand, i int) { // names of its own
			name := fmt.Sprintf("w%d", w)
			kind, q := "CONSTRAINT", "CREATE CONSTRAINT %s IF NOT EXISTS FOR (n:"+name+") REQUIRE n.p IS UNIQUE"
			if i%2 == 1 {
				kind, q = "INDEX", "CREATE INDEX %s IF NOT EXISTS FOR (n:"+name+") ON (n.p)"
			}
			c, stop := context.WithTimeout(ctx, time.Duration(r.IntN(60000))*time.Microsecond)
			err := sfRun(c, engines[r.IntN(2)], fmt.Sprintf(q, name))
			stop()
			n, all := srDefs(t, o, name)
			if err == nil {
				ok.Add(1)
				if n != 1 || all[len(all)-3] != sfOnline[len(sfOnline)-1] {
					falseOnes.Add(1)
					t.Errorf("UNTRUE success, and %q", all)
				}
			} else {
				failed.Add(1)
				if n != 0 && sfFate(err) == "nothing" {
					t.Logf("failed (%v) and left %q", err, all)
				}
				if sfFate(err) != "nothing" {
					t.Errorf("fate %v", err)
				}
			}
			if err := sfRun(ctx, engines[r.IntN(2)], "DROP "+kind+" "+name+" IF EXISTS"); err != nil {
				t.Errorf("drop: %v", err)
			}
			if n, all := srDefs(t, o, name); n != 0 {
				t.Errorf("UNTRUE after DROP: %q", all)
			}
		})
	}
	for range 2 {
		worker(func(r *rand.Rand, _ int) {
			_ = sfRun(ctx, engines[r.IntN(2)], fmt.Sprintf("CREATE (:w%d {p: %d})", r.IntN(4), r.Uint32()))
			time.Sleep(time.Millisecond)
		})
	}
	worker(func(r *rand.Rand, _ int) {
		if err := engines[r.IntN(2)].RefreshStatistics(ctx); err != nil {
			t.Logf("statistics: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	})
	fin := make(chan struct{})
	go func() { wg.Wait(); close(fin) }()
	select {
	case <-fin:
	case <-time.After(80 * time.Second):
		t.Fatal("HANG")
	}
	t.Logf("ok %d failed %d false %d", ok.Load(), failed.Load(), falseOnes.Load())
}

// TestTwoEnginesCreateOneRule_4159: one rule under two names from two engines, with contexts that end: a success means that the rule is in force.
func TestTwoEnginesCreateOneRule_4159(t *testing.T) {
	quietLogs(t)
	env := testfw.Begin(t)
	o, a, closeStore := openPanicStore(t, &paged.Options{})
	defer closeStore()
	b := cypher.NewEngineWithOpened(o)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	if err := sfRun(ctx, a, "CREATE (:R {p: 1})"); err != nil {
		t.Fatal(err)
	}
	ok := 0
	for i := range 150 {
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for j, e := range []*cypher.Engine{a, b} {
			short := time.Duration(500+env.Rand().IntN(12000)) * time.Microsecond
			wg.Go(func() {
				c, stop := context.WithTimeout(ctx, short)
				defer stop()
				errs[j] = sfRun(c, e, "CREATE CONSTRAINT "+[]string{"x", "y"}[j]+" IF NOT EXISTS FOR (n:R) REQUIRE n.p IS UNIQUE")
			})
		}
		wg.Wait()
		dup := sfRun(ctx, b, "CREATE (:R {p: 1})")
		if (errs[0] == nil || errs[1] == nil) && dup == nil {
			t.Fatalf("UNTRUE round %d: %v, %v, and an equal value is accepted", i, errs[0], errs[1])
		}
		if errs[0] == nil && errs[1] == nil {
			ok++
		}
		for _, n := range []string{"x", "y"} {
			if err := sfRun(ctx, a, "DROP CONSTRAINT "+n+" IF EXISTS"); err != nil {
				t.Error(err)
			}
		}
		if sfState(t, o, "x")+sfState(t, o, "y") != "" {
			t.Errorf("round %d: left %q %q", i, sfState(t, o, "x"), sfState(t, o, "y"))
		}
		if dup == nil { // both failed: take the second node away
			if err := sfRun(ctx, a, "MATCH (n:R) WITH n SKIP 1 DELETE n"); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Logf("both succeeded in %d of 150", ok)
}

// TestRefusedCreateWasNeverInForce_4159: a write parked on one engine keeps its CREATE CONSTRAINT from the
// planner catalogue until the context ends. Another engine that says IF NOT EXISTS meanwhile succeeds only
// with a rule that stays. The write begins behind the last wait for snapshots, so it is the schema gate that
// the first engine waits for, in the transaction that makes the definition ONLINE.
func TestRefusedCreateWasNeverInForce_4159(t *testing.T) {
	quietLogs(t)
	testfw.Begin(t)
	ctx := t.Context()
	h := &ddlGateHold{entered: make(chan struct{}), release: make(chan struct{}), done: make(chan error, 1)}
	var step atomic.Int64
	step.Store(-1 << 40)
	var a *cypher.Engine
	o, eng, closeStore := openPanicStore(t, &paged.Options{CommitHooks: &commithold.Hooks{AfterPublish: func(uint64, uint64) {
		if step.Add(1) == 3 { // the definition, the fence, the entries
			go func() { h.done <- sfRun(ctx, a, "CALL gate.hold() YIELD x CREATE (:Z {x: x})") }()
			<-h.entered
		}
	}}})
	a = eng
	defer closeStore()
	b := cypher.NewEngineWithOpened(o)
	registerDDLGateHold(t, a, h)
	if err := sfRun(ctx, a, "CREATE (:R {p: 1})"); err != nil {
		t.Fatal(err)
	}
	const q = "CREATE CONSTRAINT x IF NOT EXISTS FOR (n:R) REQUIRE n.p IS UNIQUE"
	first, second := make(chan error, 1), make(chan error, 1)
	step.Store(0)
	go func() {
		short, cancel := context.WithTimeout(ctx, 800*time.Millisecond)
		defer cancel()
		first <- sfRun(short, a, q)
	}()
	<-h.entered
	time.Sleep(200 * time.Millisecond)
	if sfState(t, o, "x") == sfOnline {
		t.Error("ONLINE before the gate is held")
	}
	go func() { second <- sfRun(ctx, b, q) }()
	ferr := <-first
	if !errors.Is(ferr, context.DeadlineExceeded) || sfFate(ferr) != "nothing" {
		t.Errorf("the first engine: %v, want its deadline alone", ferr)
	}
	close(h.release)
	if err := errors.Join(<-h.done, <-second); err != nil {
		t.Fatal(err)
	}
	if err := sfRun(ctx, b, "CREATE (:R {p: 1})"); err == nil || sfState(t, o, "x") != sfOnline {
		t.Errorf("UNTRUE success of the second engine: state %q, and an equal value: %v", sfState(t, o, "x"), err)
	}
}

// TestDropsOfOneName_4159: two engines that drop one definition at once. With IF EXISTS both succeed; without
// it at least one does, and the other may say that there is none. The definition is gone.
func TestDropsOfOneName_4159(t *testing.T) {
	quietLogs(t)
	testfw.Begin(t)
	ctx := t.Context()
	o, a, closeStore := openPanicStore(t, &paged.Options{})
	defer closeStore()
	es := []*cypher.Engine{a, cypher.NewEngineWithOpened(o)}
	for _, k := range []struct {
		create, drop string
		none         error
	}{
		{"CREATE INDEX x FOR (n:R) ON (n.p)", "DROP INDEX x", graphindex.ErrIndexNotFound},
		{"CREATE CONSTRAINT x FOR (n:R) REQUIRE n.p IS UNIQUE", "DROP CONSTRAINT x", exec.ErrConstraintNotFound},
	} {
		for i := range 60 {
			if err := sfRun(ctx, es[i%2], k.create); err != nil {
				t.Fatal(err)
			}
			drop, ifExists := k.drop, i%4 < 2
			if ifExists {
				drop += " IF EXISTS"
			}
			errs := make([]error, 2)
			var wg sync.WaitGroup
			for j, e := range es {
				wg.Go(func() { errs[j] = sfRun(ctx, e, drop) })
			}
			wg.Wait()
			failed := 0
			for _, err := range errs {
				if err != nil {
					failed++
					if ifExists || !errors.Is(err, k.none) {
						t.Errorf("%s: %v", drop, err)
					}
				}
			}
			if failed > 1 || sfState(t, o, "x") != "" {
				t.Fatalf("%s twice: %v; state %q", drop, errs, sfState(t, o, "x"))
			}
		}
	}
}
