package storeio_test

import (
	"bufio"
	"bytes"
	"context"
	stdcsv "encoding/csv"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/io/csv"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/dot"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/graphml"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/internal/storeio"
	"github.com/FlavioCFOliveira/GoGraph/graph/io/jsonl"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/graph/mvcc"
	"github.com/FlavioCFOliveira/GoGraph/internal/synclatency"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

// parsedEdge is one edge of a parsed export.
type parsedEdge struct {
	src, dst string
	w        int64
}

// parsed is an export read back: its node keys (nil for CSV, which lists
// none) and its edges.
type parsed struct {
	nodes map[string]bool
	edges []parsedEdge
}

// snapshotExporter is one store writer and the parser of its output.
type snapshotExporter struct {
	name  string
	write func(context.Context, io.Writer, *storeio.Graph) error
	parse func([]byte) (parsed, error)
}

var dotEdge = regexp.MustCompile(`^ {2}"?([^"]*)"? -> "?([^"]*)"?(?: \[label="(-?\d+)"\])?;$`)
var dotNode = regexp.MustCompile(`^ {2}"?([^"]*)"?;$`)

var snapshotExporters = []snapshotExporter{
	{
		name: "csv",
		write: func(ctx context.Context, w io.Writer, g *storeio.Graph) error {
			_, err := csv.WriteStoreCtx(ctx, w, g, csv.DefaultOptions())
			return err
		},
		parse: func(b []byte) (parsed, error) {
			rows, err := stdcsv.NewReader(bytes.NewReader(b)).ReadAll()
			if err != nil {
				return parsed{}, err
			}
			var p parsed
			for _, r := range rows {
				w, err := strconv.ParseInt(r[2], 10, 64)
				if err != nil {
					return parsed{}, err
				}
				p.edges = append(p.edges, parsedEdge{r[0], r[1], w})
			}
			return p, nil
		},
	},
	{
		name:  "dot",
		write: dot.WriteStoreCtx,
		parse: func(b []byte) (parsed, error) {
			p := parsed{nodes: map[string]bool{}}
			sc := bufio.NewScanner(bytes.NewReader(b))
			for sc.Scan() {
				line := sc.Text()
				if m := dotEdge.FindStringSubmatch(line); m != nil {
					var w int64
					if m[3] != "" {
						v, err := strconv.ParseInt(m[3], 10, 64)
						if err != nil {
							return parsed{}, err
						}
						w = v
					}
					p.edges = append(p.edges, parsedEdge{m[1], m[2], w})
					p.nodes[m[1]], p.nodes[m[2]] = true, true
				} else if m := dotNode.FindStringSubmatch(line); m != nil {
					p.nodes[m[1]] = true
				} else if line != "digraph G {" && line != "}" {
					return parsed{}, fmt.Errorf("unexpected DOT line %q", line)
				}
			}
			return p, sc.Err()
		},
	},
	{
		name:  "graphml",
		write: graphml.WriteStoreCtx,
		parse: func(b []byte) (parsed, error) {
			var doc struct {
				Nodes []struct {
					ID string `xml:"id,attr"`
				} `xml:"graph>node"`
				Edges []struct {
					Src  string `xml:"source,attr"`
					Dst  string `xml:"target,attr"`
					Data string `xml:"data"`
				} `xml:"graph>edge"`
			}
			if err := xml.Unmarshal(b, &doc); err != nil {
				return parsed{}, err
			}
			p := parsed{nodes: map[string]bool{}}
			for _, n := range doc.Nodes {
				p.nodes[n.ID] = true
			}
			for _, e := range doc.Edges {
				w, err := strconv.ParseInt(e.Data, 10, 64)
				if err != nil {
					return parsed{}, err
				}
				p.edges = append(p.edges, parsedEdge{e.Src, e.Dst, w})
			}
			return p, nil
		},
	},
	{
		name: "jsonl",
		write: func(ctx context.Context, w io.Writer, g *storeio.Graph) error {
			_, err := jsonl.WriteStoreCtx(ctx, w, g)
			return err
		},
		parse: func(b []byte) (parsed, error) {
			p := parsed{nodes: map[string]bool{}}
			for _, line := range bytes.Split(bytes.TrimSuffix(b, []byte("\n")), []byte("\n")) {
				var r jsonl.Record
				if err := json.Unmarshal(line, &r); err != nil {
					return parsed{}, err
				}
				switch r.Type {
				case "node":
					p.nodes[*r.ID] = true
				case "edge":
					p.edges = append(p.edges, parsedEdge{*r.Src, *r.Dst, r.Weight})
				}
			}
			return p, nil
		},
	},
}

// Shape of the concurrent workload. Writer w owns two accounts, joined to
// "bank" with weights that always sum to 2*balance, and commits, in every
// transaction k = 1, 2, …: both account weights moved to balance∓k, one new
// node "w<w>-<k>" and the pair hub → node (k), node → hub (-k). A consistent
// snapshot therefore shows, for each writer, some K ≥ 0 with the accounts at
// balance-K and balance+K and exactly the nodes 1..K with both edges.
//
// fillerNodes nodes "f<i>-<padding>", created first so they have the lowest
// ids, form a chain whose export exceeds every writer's output buffer (at
// most 64 KiB; the padding keeps the node count, and the test's cost, low): the
// export flushes while it is still in the filler, before it reads any node
// the writers touch, and the test's io.Writer holds that flush until the
// writers have committed again (stallWriter). Every export therefore reads
// the writers' nodes after commits that its snapshot must not see.
const (
	concurrentWriters = 4
	balance           = 1_000_000
	exportRounds      = 3
	fillerNodes       = 1500
)

// stallWriter buffers an export; its first Write blocks until the writers
// have committed stallCommits more transactions.
type stallWriter struct {
	bytes.Buffer
	commits *atomic.Int64
	until   int64
	stalled bool
	err     error
}

const fillerPadding = "0123456789abcdefghijklmnopqrstuvwxyz"

const stallCommits = 2 * concurrentWriters

func (s *stallWriter) Write(p []byte) (int, error) {
	if !s.stalled {
		s.stalled = true
		deadline := time.Now().Add(30 * time.Second)
		for s.commits.Load() < s.until {
			if time.Now().After(deadline) {
				s.err = errors.New("writers committed nothing during the export")
				break
			}
			time.Sleep(time.Millisecond)
		}
	}
	return s.Buffer.Write(p)
}

func account(w int, side string) string { return fmt.Sprintf("acc%d%s", w, side) }

// checkSnapshot verifies the workload invariant on one parsed export and
// returns each writer's K.
func checkSnapshot(p parsed) ([concurrentWriters]int64, error) {
	var ks [concurrentWriters]int64
	weights := map[[2]string][]int64{}
	fillers := 0
	for _, e := range p.edges {
		if strings.HasPrefix(e.src, "f") {
			fillers++
			continue
		}
		weights[[2]string{e.src, e.dst}] = append(weights[[2]string{e.src, e.dst}], e.w)
		if p.nodes != nil && (!p.nodes[e.src] || !p.nodes[e.dst]) {
			return ks, fmt.Errorf("edge %s -> %s names a node the export does not list", e.src, e.dst)
		}
	}
	one := func(src, dst string) (int64, error) {
		ws := weights[[2]string{src, dst}]
		if len(ws) != 1 {
			return 0, fmt.Errorf("%s -> %s appears %d times, want 1", src, dst, len(ws))
		}
		return ws[0], nil
	}
	pairs := 0
	for w := range concurrentWriters {
		a, err := one("bank", account(w, "a"))
		if err != nil {
			return ks, err
		}
		b, err := one("bank", account(w, "b"))
		if err != nil {
			return ks, err
		}
		k := balance - a
		if b != balance+k || k < 0 {
			return ks, fmt.Errorf("writer %d: torn transfer: accounts at %d and %d", w, a, b)
		}
		ks[w] = k
		for j := int64(1); j <= k; j++ {
			n := fmt.Sprintf("w%d-%d", w, j)
			out, err := one("hub", n)
			if err != nil {
				return ks, fmt.Errorf("writer %d at K=%d: %w", w, k, err)
			}
			if out != j {
				return ks, fmt.Errorf("writer %d at K=%d: hub -> %s = %d, want %d", w, k, n, out, j)
			}
			back, err := one(n, "hub")
			if err != nil {
				return ks, fmt.Errorf("writer %d at K=%d: %w", w, k, err)
			}
			if back != -j {
				return ks, fmt.Errorf("writer %d at K=%d: %s -> hub = %d, want %d", w, k, n, back, -j)
			}
		}
		if p.nodes != nil && p.nodes[fmt.Sprintf("w%d-%d", w, k+1)] {
			return ks, fmt.Errorf("writer %d at K=%d: node w%d-%d of a later transaction is visible", w, k, w, k+1)
		}
		pairs += int(k)
	}
	if fillers != fillerNodes-1 {
		return ks, fmt.Errorf("export holds %d filler edges, want %d", fillers, fillerNodes-1)
	}
	if want := fillerNodes - 1 + 2*concurrentWriters + 2*pairs; len(p.edges) != want {
		return ks, fmt.Errorf("export holds %d edges, want %d for K=%v", len(p.edges), want, ks)
	}
	return ks, nil
}

// TestWriteStore_ConsistentUnderConcurrentWriters proves that every store
// writer exports one snapshot while writers commit concurrently: each export
// satisfies the workload invariant that only a single committed state
// satisfies (no torn transfer, no half-visible transaction, no transaction
// visible without its predecessors). The store is durable, on the test's
// temporary directory, with a seeded fsync latency so commits keep their
// fsync window on a RAM drive; the weight encodings with and without the
// adjacency weight copy are both exercised, since a transfer rewrites the
// copies in both endpoints.
func TestWriteStore_ConsistentUnderConcurrentWriters(t *testing.T) {
	t.Parallel()
	for _, m := range []weightMode{weightModes[0], weightModes[1]} {
		t.Run(m.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			o, err := store.OpenPagedCtx(ctx, t.TempDir(),
				store.Options[string, int64]{
					Codec: txn.NewStringCodec(), WeightCodec: m.codec,
					SyncLatency: synclatency.ForTest(t), PageCacheBytes: 4 << 20,
				}, &paged.Options{WeightCopy: m.copyMode})
			if err != nil {
				t.Fatalf("OpenPagedCtx: %v", err)
			}
			t.Cleanup(func() {
				if err := o.CloseCtx(context.Background()); err != nil {
					t.Errorf("Close: %v", err)
				}
			})
			g := o.Paged()

			var accounts [concurrentWriters][2]uint64
			err = g.Update(ctx, func(tx *paged.Tx[string, int64]) error {
				var prev uint64
				for i := range fillerNodes {
					f, _, err := tx.MergeNode(ctx, fmt.Sprintf("f%d-%s", i, fillerPadding))
					if err != nil {
						return err
					}
					if i > 0 {
						if _, err := tx.CreateRel(ctx, prev, f, paged.DefaultRelType, 1, nil); err != nil {
							return err
						}
					}
					prev = f
				}
				bank, _, err := tx.MergeNode(ctx, "bank")
				if err != nil {
					return err
				}
				if _, _, err := tx.MergeNode(ctx, "hub"); err != nil {
					return err
				}
				for w := range concurrentWriters {
					for i, side := range []string{"a", "b"} {
						acc, _, err := tx.MergeNode(ctx, account(w, side))
						if err != nil {
							return err
						}
						if accounts[w][i], err = tx.CreateRel(ctx, bank, acc, paged.DefaultRelType, balance, nil); err != nil {
							return err
						}
					}
				}
				return nil
			})
			if err != nil {
				t.Fatalf("setup: %v", err)
			}

			wctx, stop := context.WithCancel(ctx)
			var (
				wg      sync.WaitGroup
				commits atomic.Int64
				errs    = make(chan error, concurrentWriters)
			)
			for w := range concurrentWriters {
				wg.Go(func() {
					for k := int64(1); wctx.Err() == nil; k++ {
						err := g.Update(wctx, func(tx *paged.Tx[string, int64]) error {
							if err := tx.SetRelWeight(wctx, accounts[w][0], balance-k); err != nil {
								return err
							}
							if err := tx.SetRelWeight(wctx, accounts[w][1], balance+k); err != nil {
								return err
							}
							hub, ok, err := tx.NodeID(wctx, "hub")
							if err != nil || !ok {
								return fmt.Errorf("hub: %v, %w", ok, err)
							}
							n, _, err := tx.MergeNode(wctx, fmt.Sprintf("w%d-%d", w, k))
							if err != nil {
								return err
							}
							if _, err := tx.CreateRel(wctx, hub, n, paged.DefaultRelType, k, nil); err != nil {
								return err
							}
							_, err = tx.CreateRel(wctx, n, hub, paged.DefaultRelType, -k, nil)
							return err
						})
						var conflict *mvcc.Conflict
						if errors.As(err, &conflict) && wctx.Err() == nil {
							// Every writer extends the hub's adjacency: a
							// transaction that lost to a committed one is a
							// serialization failure, retried on a new
							// snapshot as Graph.Update documents.
							k--
							continue
						}
						if err != nil {
							if wctx.Err() == nil {
								errs <- fmt.Errorf("writer %d tx %d: %w", w, k, err)
							}
							return
						}
						commits.Add(1)
					}
				})
			}

			var first, last [concurrentWriters]int64
			for round := range exportRounds {
				for _, ex := range snapshotExporters {
					select {
					case err := <-errs:
						stop()
						wg.Wait()
						t.Fatal(err)
					default:
					}
					b := &stallWriter{commits: &commits, until: commits.Load() + stallCommits}
					if err := ex.write(ctx, b, g); err != nil {
						t.Errorf("%s round %d: export: %v", ex.name, round, err)
						continue
					}
					if b.err != nil {
						t.Errorf("%s round %d: %v", ex.name, round, b.err)
					}
					p, err := ex.parse(b.Bytes())
					if err != nil {
						t.Errorf("%s round %d: parse: %v", ex.name, round, err)
						continue
					}
					ks, err := checkSnapshot(p)
					if err != nil {
						t.Errorf("%s round %d: export is not one snapshot: %v", ex.name, round, err)
						continue
					}
					if round == 0 && ex.name == snapshotExporters[0].name {
						first = ks
					}
					last = ks
				}
			}
			stop()
			wg.Wait()
			close(errs)
			for err := range errs {
				if !errors.Is(err, context.Canceled) {
					t.Error(err)
				}
			}
			if first == last {
				t.Errorf("no writer advanced across the exports (K=%v): the exports did not run concurrently with commits", last)
			}
		})
	}
}
