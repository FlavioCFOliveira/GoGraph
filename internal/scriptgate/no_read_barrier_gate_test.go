package scriptgate

// no_read_barrier_gate_test.go — rmp #2344 AC4: pin, as a test rather than as
// prose, that NO read path acquires a barrier.
//
// # What rmp #2344 removed, and what this gate forbids
//
// rmp #2344 removed lpg.Graph.View(fn func()): a BRACKET that ran fn while
// holding the visibility barrier (visGate.WeakLockAuto) and let fn read the
// newest stored values through unversioned accessors. Since an ordinary write
// held that barrier shared, the bracket excluded nothing and its reader saw
// other transactions' uncommitted work (7040 partial-transaction observations
// against zero from a snapshot reader over 6 488 034 reads).
//
// The method NAME was never the defect. The current View(ctx) of graph.GraphV2
// (graph/lpg/readview_v2.go, graph/lpg/paged/graph.go) returns a view pinned
// at a horizon-registered snapshot (paged.Graph.pin) and takes no lock; task
// 3705 established that from the code and from TestViewSnapshotIsolation in
// graph/lpg/paged. So the gate forbids the SHAPE of the removed reader, in
// three rules checked on the syntax tree of every Go file of the module:
//
//   - bracket: a method named View that takes a function argument, declared
//     or called. A snapshot view is a value the caller reads and closes; only
//     a barrier reader needs to run the caller's code inside itself.
//   - lock in a view opener: a method named View whose body acquires a lock
//     or a barrier (Lock, RLock, TryLock, TryRLock, WeakLock*, StrongLock*).
//     Opening a view registers a snapshot; it never excludes writers.
//   - external barrier: a visGate or visMu field reached from outside
//     graph/lpg, which owned the barrier while it existed.
//
// # Why this is a gate and not a comment
//
// A reintroduced barrier on a read path restores the reader-starvation shape
// rmp #2274 measured at -51x and, read through unversioned accessors, the
// isolation failure above. The suite would stay green on the first, because a
// barrier costs scaling and not correctness. A SOURCE gate checks the
// structure, with no timing-dependent oracle; TestViewSnapshotIsolation is the
// behavioural complement for what a view reads.

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestNoReadBarrierGate walks the module and fails on every site that breaks
// one of the rules of [readBarrierSites].
func TestNoReadBarrierGate(t *testing.T) {
	t.Parallel()
	root := moduleRoot(t)

	var sites []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			// Skip VCS, build output and the reference clones a spike may have left.
			//
			// ".claude" carries agent tooling state, and in particular NESTED GIT
			// WORKTREES (.claude/worktrees/*) — a second checkout of this very
			// module. Without this the walk reads that checkout's own graph/lpg
			// sources as if they were external callers and reports every
			// legitimate in-lpg site as a violation. A nested checkout is not
			// this module's source.
			switch info.Name() {
			case ".git", "vendor", "testdata", ".claude":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		rel, rerr := filepath.Rel(root, path)
		if rerr != nil {
			rel = path
		}
		rel = filepath.ToSlash(rel)
		// This gate's own self-test holds forbidden sources as literals; they are
		// strings, not syntax, but exempting the file keeps the walk independent
		// of that.
		if strings.HasSuffix(rel, "no_read_barrier_gate_test.go") {
			return nil
		}
		b, rerr := os.ReadFile(path) //nolint:gosec // walking the module's own tree
		if rerr != nil {
			return rerr
		}
		found, rerr := readBarrierSites(rel, b)
		if rerr != nil {
			return rerr
		}
		sites = append(sites, found...)
		return nil
	})
	if err != nil {
		t.Fatalf("walking the module: %v", err)
	}
	if len(sites) != 0 {
		t.Errorf("a barrier read path is back, at %d site(s):\n%s\n\n"+
			"rmp #2344 removed lpg.Graph.View(fn func()), which ran fn under the shared "+
			"visibility barrier and read unversioned state: it provided NO isolation (7040 "+
			"partial-transaction observations against ZERO from a snapshot reader over "+
			"6 488 034 reads) and restored the reader starvation rmp #2274 measured at -51x. "+
			"A reader that needs a consistent view of DATA takes a SNAPSHOT (Graph.View(ctx), "+
			"or Graph.BeginRead + Graph.ReadAt + Graph.EndRead), which takes no lock",
			len(sites), strings.Join(sites, "\n"))
	}
}

// readBarrierSites returns one line per site of src, the Go file at the
// module-relative slash path rel, that breaks a rule of this gate (see the
// file comment): a View method taking or given a function argument, a View
// method acquiring a lock, or a visGate / visMu field reached outside
// graph/lpg. A file that does not parse is an error: the gate cannot vouch
// for it.
func readBarrierSites(rel string, src []byte) ([]string, error) {
	if !bytes.Contains(src, []byte("View")) && !bytes.Contains(src, []byte("visGate")) &&
		!bytes.Contains(src, []byte("visMu")) {
		return nil, nil // nothing a rule could match; skip the parse
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", rel, err)
	}
	external := !strings.HasPrefix(rel, "graph/lpg/")
	var sites []string
	report := func(n ast.Node, rule string) {
		sites = append(sites, fmt.Sprintf("  %s: %s", fset.Position(n.Pos()), rule))
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			if n.Recv == nil || n.Name.Name != "View" {
				return true
			}
			for _, p := range n.Type.Params.List {
				if _, ok := p.Type.(*ast.FuncType); ok {
					report(n, "bracket: View declared with a function parameter (the removed barrier reader's shape)")
					break
				}
			}
			if n.Body != nil {
				ast.Inspect(n.Body, func(m ast.Node) bool {
					if c, ok := m.(*ast.CallExpr); ok {
						if s, ok := c.Fun.(*ast.SelectorExpr); ok && isLockMethod(s.Sel.Name) {
							report(c, "lock in a view opener: View acquires "+s.Sel.Name)
						}
					}
					return true
				})
			}
		case *ast.CallExpr:
			s, ok := n.Fun.(*ast.SelectorExpr)
			if !ok || s.Sel.Name != "View" {
				return true
			}
			for _, a := range n.Args {
				if _, ok := a.(*ast.FuncLit); ok {
					report(n, "bracket: View called with a function argument (the removed barrier reader's shape)")
					break
				}
			}
		case *ast.SelectorExpr:
			if external && (n.Sel.Name == "visGate" || n.Sel.Name == "visMu") {
				report(n, "external barrier: "+n.Sel.Name+" reached from outside graph/lpg")
			}
		}
		return true
	})
	return sites, nil
}

// isLockMethod reports whether name is a lock or barrier acquisition: the
// sync.Mutex / sync.RWMutex acquisitions and the WeakLock* / StrongLock*
// family of the removed visibility gate.
func isLockMethod(name string) bool {
	switch name {
	case "Lock", "RLock", "TryLock", "TryRLock":
		return true
	}
	return strings.HasPrefix(name, "WeakLock") || strings.HasPrefix(name, "StrongLock")
}

// TestReadBarrierSitesRules proves each rule of the gate on fixed sources: it
// fires on the removed barrier reader verbatim (rmp #2344, graph/lpg/lpg.go at
// 5a71cc1c^) and on each variant of it, and stays silent on the current
// snapshot View implementations and on comments.
func TestReadBarrierSitesRules(t *testing.T) {
	testfw.Begin(t)
	cases := []struct {
		name, rel, src string
		want           []string // substrings, one per expected site, in order
	}{
		{
			name: "removed barrier reader verbatim",
			rel:  "graph/lpg/lpg.go",
			src: `package lpg
func (g *Graph[N, W]) View(fn func()) {
	gid := g.barrier.enterReader()
	defer g.barrier.exitReader(gid)
	visTok := g.visGate.WeakLockAuto()
	defer g.visGate.WeakUnlock(visTok)
	fn()
}`,
			want: []string{"bracket: View declared", "View acquires WeakLockAuto"},
		},
		{
			name: "bracket call site outside graph/lpg",
			rel:  "cypher/x.go",
			src:  "package cypher\nfunc f(g G) { g.View(func() { read() }) }",
			want: []string{"bracket: View called"},
		},
		{
			name: "snapshot-shaped View that takes a read lock",
			rel:  "graph/lpg/paged/graph.go",
			src: `package paged
func (g *Graph[N, W]) View(ctx context.Context) (graph.View[N, W], error) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return &ReadView[N, W]{g: g}, nil
}`,
			want: []string{"View acquires RLock"},
		},
		{
			name: "barrier reached from outside graph/lpg",
			rel:  "cypher/y.go",
			src:  "package cypher\nfunc f(g G) { t := g.visGate.WeakLockAuto(); _ = t }",
			want: []string{"external barrier: visGate"},
		},
		{
			name: "barrier inside graph/lpg is its owner",
			rel:  "graph/lpg/ddl.go",
			src:  "package lpg\nfunc (g *Graph) ddl() { g.visMu.Lock(); g.visMu.Unlock() }",
		},
		{
			name: "current paged View pins a snapshot",
			rel:  "graph/lpg/paged/graph.go",
			src: `package paged
func (g *Graph[N, W]) View(ctx context.Context) (graph.View[N, W], error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	slot, s := g.pin()
	return &ReadView[N, W]{g: g, snap: s, slot: slot, owns: true}, nil
}`,
		},
		{
			name: "current lpg View delegates",
			rel:  "graph/lpg/readview_v2.go",
			src:  "package lpg\nfunc (g *Graph[N, W]) View(ctx context.Context) (graph.View[N, W], error) { return g.backend.View(ctx) }",
		},
		{
			name: "comment names the removed method",
			rel:  "cypher/z.go",
			src:  "package cypher\n// Graph.View(fn func()) used g.visGate.WeakLockAuto(); see rmp #2344.\nfunc f() {}",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readBarrierSites(tc.rel, []byte(tc.src))
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %d site(s), want %d:\n%s", len(got), len(tc.want), strings.Join(got, "\n"))
			}
			for i, w := range tc.want {
				if !strings.Contains(got[i], w) {
					t.Errorf("site %d = %q, want it to contain %q", i, got[i], w)
				}
			}
		})
	}
	if _, err := readBarrierSites("graph/bad.go", []byte("package graph\nfunc View( {")); err == nil {
		t.Error("an unparsable file was accepted; the gate must refuse what it cannot read")
	}
}

// moduleRoot walks up from the working directory to the directory holding go.mod.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	for {
		if _, serr := os.Stat(filepath.Join(dir, "go.mod")); serr == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found walking up from the working directory")
		}
		dir = parent
	}
}
