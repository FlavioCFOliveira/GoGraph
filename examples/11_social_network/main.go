// Example 11_social_network — an end-to-end social-network workload over a
// labelled property graph (LPG): PageRank influence ranking, Leiden
// community detection, a manual friend-of-friend recommendation walk, and a
// structural-analytics pass (k-core, triangles, diameter, reachability), all
// over ONE seeded, scale-parametrised social graph.
//
// It generates a realistic friendship network whose shape is fixed by the
// RNG seed, freezes it into an immutable CSR snapshot, and reads it four
// ways:
//
//   - PageRank influence ranking — who is most central, reported as a
//     deterministic top-k of influencer ids ([centrality.PageRank]).
//   - Leiden community detection — which clusters the friendships form,
//     reported as a community-count band and a modularity lower bound
//     ([community.LeidenCtx]).
//   - Friend-of-friend recommendation — who a fixed seed user should
//     befriend next, an undirected two-hop Cypher query
//     (s)-[:FRIEND]-(f)-[:FRIEND]-(c) over the live graph, cross-checked
//     against a manual walk over the symmetric CSR projection.
//   - Structural analytics — the dense k-core ([search.KCore]), the global
//     triangle count and clustering coefficient ([search.CountTriangles]),
//     the diameter that underwrites the small-world claim ([search.Diameter]),
//     and the reachable set from the seed user ([search.TransitiveClosure],
//     cross-checked against a BFS ground truth).
//
// The output is split into deterministic *facts* (bare lines: counts,
// influencer ids, community count, recommendation result, structural
// invariants — reproducible for a fixed seed) and volatile *telemetry*
// (lines prefixed with "# ": per-stage wall-clock, allocations, and live
// heap — varies per run and per machine). A regression test pins the facts
// and ignores the telemetry.
//
// # Model
//
//	(:User {id, name, community})            // id is "u%07d" in creation order
//	(:User)-[:FRIEND]->(:User)               // one stored relationship per friendship
//
// Friendship is symmetric, but each friendship is stored ONCE, as one
// directed FRIEND relationship. Every reader treats it as undirected: the
// friend-of-friend recommendation queries the undirected pattern
// -[:FRIEND]-, and PageRank, Leiden and the structural analytics run over
// the symmetric projection of the store (each stored relationship becomes
// one entry at each endpoint), where degree heterogeneity still yields a
// meaningful centrality.
//
// # Engine
//
// The graph lives on the paged engine's in-memory mode (paged.OpenInMemory: a
// private temporary store with no fsync, removed when the graph closes). The
// analytics run over an in-RAM CSR projected from one snapshot of the store
// (graph/csr/storecsr.Build, then CSR.BuildSymmetricBudget), every array of
// which is charged to the store's shared memory budget before it is
// allocated and released when the analytics end. CSR node ids are the store's
// node ids; a key index built from one read view resolves them to user ids.
//
// # Topology — per-community Barabási–Albert blocks + a sparse bridge layer
//
// The generative model was chosen with the project's graph-theory-expert
// sub-agent so that ONE graph serves all three analytics. Verbatim:
//
//	GENERATIVE MODEL: per-community Barabási–Albert (BA) blocks + a sparse
//	bridge layer. Why this model: it is the only candidate that is natively
//	single-pass and O(E) with no rejection loop. BA gives a heavy degree
//	tail (gamma=3) per block -> meaningful PageRank influencers; separate
//	blocks + sparse bridges give assortative community structure -> Leiden
//	recovers the planted partition; triangle-rich BA neighbourhoods give a
//	non-trivial intra-community friend-of-friend set. (DCSBM = principled
//	but needs a power-law sequence + sparse edge sampler; LFR = the
//	benchmark gold standard but rejection-heavy — both over-engineered for
//	an example.) Refs: Barabási & Albert, Science 286:509 (1999);
//	Holland-Laskey-Leinhardt, Social Networks 5:109 (1983); Newman,
//	Networks 2e §13 (linear-time target-list sampling). Modularity: Newman &
//	Girvan, Phys. Rev. E 69:026113 (2004), Q ≈ (intra-edge fraction) − 1/K.
//	Detectability: Abbe, JMLR 18(177) (2017), SNR=(a−b)²/[K(a+(K−1)b)].
//
//	PARAMETER REGIME (validate()):
//	 1. K >= 3                          (so Q_max = 1−1/K can exceed 0.5)
//	 2. m >= 1 AND s >= m+1             (each BA block connected BY CONSTRUCTION)
//	 3. B >= K−1, laid as a spanning tree over blocks first  (whole graph
//	                                    connected structurally, not by luck)
//	 4. B <= rho·K·m·s, rho ∈ [0.01,0.05]  (intra fraction high -> Q ≈
//	                                    (1−1/K)−rho ∈ [0.4,0.7])
//	 5. SNR = (a−b)²/(K(a+(K−1)b)) >= 2, a≈2m, b≈2B/N  (detectability margin)
//	 Small default: K=4, s=64, m=2, B=8 -> Q≈0.73; assert Q>=0.55 & comms∈[3,5].
//
//	FoF (fixed seed user u, sorted by shared-friend count, tie-break by id):
//	 - count of distinct FoF candidates  -> DETERMINISTIC fact, pin it.
//	 - exact ordered list (id tie-break) -> DETERMINISTIC fact, pin it.
//	 - "every candidate is in community(u)" -> a THEOREM iff u is placed away
//	   from any bridge (no bridge on u or its direct friends).
//	 - "top recommendation is same-community as u" -> guarantee only under
//	   that bridge-free-neighbourhood placement.
//
// The generator follows this regime exactly. The fixed seed user is node 0
// (the first-born hub of community 0); the bridge layer is laid down so that
// neither node 0 nor any of its direct friends is a bridge endpoint, which
// makes "every friend-of-friend candidate is in the seed user's community"
// a theorem of the construction (see buildBridges and friendsOfFriends).
//
// # Scale
//
// Run with no flags, the example builds the small deterministic default —
// four communities of sixty-four users (256 users), m=2 attachment, 8
// bridges — which builds and analyses in well under a second and is pinned
// by the regression test. Every dimension is a flag, so the same binary
// scales up to where PageRank's convergence cost and the live-heap
// footprint become observable:
//
//	go run ./examples/11_social_network -users 1000000 -communities 50 -m 4 -seed 7
//
// The deterministic facts are reproducible for a fixed -seed; only the
// telemetry (lines prefixed with "# ") varies between runs and machines.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand"
	"os"
	"runtime"
	"slices"
	"sort"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/cypher"
	"github.com/FlavioCFOliveira/GoGraph/cypher/expr"
	"github.com/FlavioCFOliveira/GoGraph/examples/internal/exprof"
	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr/storecsr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/search"
	"github.com/FlavioCFOliveira/GoGraph/search/centrality"
	"github.com/FlavioCFOliveira/GoGraph/search/community"
	"github.com/FlavioCFOliveira/GoGraph/store/txn"
)

const (
	// pageCacheBytes is the page-cache arena of the example's paged store:
	// 64 MiB, the engine's default, which holds the default network resident.
	pageCacheBytes = 64 << 20
	// closeTimeout bounds the graph's close (final checkpoint and store
	// removal).
	closeTimeout = 30 * time.Second
	// projectionAccount names the memory account the CSR projection is
	// charged to, inside the store's shared memory budget.
	projectionAccount = "example-11-projection"
)

// Node label and relationship type, plus the node property keys.
// Centralised so the model is described in exactly one place and a rename
// surfaces as a compile error everywhere it is used.
const (
	labelUser = "User"
	relFriend = "FRIEND" // (:User)-[:FRIEND]->(:User), queried as -[:FRIEND]-

	propID        = "id"
	propName      = "name"
	propCommunity = "community"
)

// config captures every scale and shape knob of the social-network
// generator. The zero value is not valid; build one with defaultConfig and
// override fields from flags (see main) or construct one directly (see the
// regression test).
type config struct {
	users       int   // total number of :User nodes (>= communities*2)
	communities int   // K — number of planted communities (>= 3)
	m           int   // BA attachment parameter: edges each new user emits
	bridges     int   // B — inter-community bridge edges (>= communities-1)
	topK        int   // how many top influencers to report as facts
	seed        int64 // RNG seed; fixes the deterministic data shape
}

// defaultConfig returns the small, deterministic default the regression
// test pins: four communities of sixty-four users (256 users) with BA
// attachment m=2 and eight bridges. By the planted-partition modularity
// identity this targets Q ≈ 0.73 (theoretical max 1 − 1/K = 0.75 for K=4),
// and each block is connected by BA construction, so the build and the
// three analytics are instantaneous — well under the short-layer budget.
func defaultConfig() config {
	return config{
		users:       256,
		communities: 4,
		m:           2,
		bridges:     8,
		topK:        4,
		seed:        1,
	}
}

// validate rejects a configuration that cannot produce the topology the
// three analytics rely on. It is checked once, at the boundary, before any
// work. The five rules implement the graph-theory-expert's parameter regime
// recorded in the package doc comment.
func (c config) validate() error {
	switch {
	case c.communities < 3:
		// Rule 1: K >= 3 so the modularity ceiling 1 − 1/K can exceed 0.5.
		return fmt.Errorf("communities must be >= 3, got %d", c.communities)
	case c.users < c.communities*2:
		return fmt.Errorf("users (%d) must be >= 2*communities (%d): each block needs at least 2 users", c.users, c.communities*2)
	case c.m < 1:
		// Rule 2: m >= 1 so every BA block is connected by construction.
		return fmt.Errorf("m must be >= 1, got %d", c.m)
	case c.topK <= 0:
		return fmt.Errorf("top-k must be > 0, got %d", c.topK)
	case c.topK > c.users:
		return fmt.Errorf("top-k (%d) exceeds users (%d)", c.topK, c.users)
	}

	// Rule 2 (cont.): the smallest block must hold at least m+1 users so the
	// BA seed clique is well-defined. communitySizes splits users as evenly
	// as it can, so the smallest block is users/communities.
	if smallest := c.users / c.communities; smallest < c.m+1 {
		return fmt.Errorf("smallest community has %d users < m+1 (%d): lower -m or raise -users", smallest, c.m+1)
	}

	// Rule 3: at least K-1 bridges, laid as a spanning tree over the blocks,
	// so the whole graph is connected structurally rather than by luck.
	if c.bridges < c.communities-1 {
		return fmt.Errorf("bridges (%d) must be >= communities-1 (%d) to connect every community", c.bridges, c.communities-1)
	}

	// Rule 4: cap the bridge budget at rho=0.05 of the intra-community edge
	// count so the intra fraction stays high and modularity lands in
	// [0.4,0.7]. Intra edges ≈ K*m*(s−m); use the average block size s.
	s := c.users / c.communities
	intra := c.communities * c.m * (s - c.m)
	if maxBridges := intra / 20; c.bridges > maxBridges { // rho = 1/20 = 0.05
		return fmt.Errorf("bridges (%d) exceeds 5%% of intra edges (%d): communities would blur, raise -users or lower -bridges", c.bridges, maxBridges)
	}
	return nil
}

func main() {
	cfg := defaultConfig()
	flag.IntVar(&cfg.users, "users", cfg.users, "total number of User nodes")
	flag.IntVar(&cfg.communities, "communities", cfg.communities, "number of planted communities (K)")
	flag.IntVar(&cfg.m, "m", cfg.m, "BA attachment parameter (edges each new user emits)")
	flag.IntVar(&cfg.bridges, "bridges", cfg.bridges, "inter-community bridge edges (B)")
	flag.IntVar(&cfg.topK, "top-k", cfg.topK, "how many top influencers to report as facts")
	flag.Int64Var(&cfg.seed, "seed", cfg.seed, "RNG seed (fixes the deterministic data shape)")
	prof := exprof.Bind(flag.CommandLine)
	flag.Parse()

	if err := prof.Run(os.Stdout, func() error {
		return run(context.Background(), os.Stdout, cfg)
	}); err != nil {
		log.Fatal(err)
	}
}

// run builds the social network described by cfg, runs the three analytics
// over it, and writes a report to w. Bare lines carry deterministic facts
// (counts, influencer ids, community count, recommendation result —
// reproducible for a fixed seed); lines prefixed with "# " carry volatile
// telemetry (per-stage durations and heap figures) that vary per run and
// per machine. All output goes to w so a test can capture and assert on the
// deterministic lines. run honours ctx cancellation between phases and on a
// periodic check inside the generator.
func run(ctx context.Context, w io.Writer, cfg config) (err error) {
	if err := cfg.validate(); err != nil {
		return fmt.Errorf("config: %w", err)
	}

	fmt.Fprintf(w, "config.users=%d\n", cfg.users)
	fmt.Fprintf(w, "config.communities=%d\n", cfg.communities)
	fmt.Fprintf(w, "config.m=%d\n", cfg.m)
	fmt.Fprintf(w, "config.bridges=%d\n", cfg.bridges)
	fmt.Fprintf(w, "config.top_k=%d\n", cfg.topK)
	fmt.Fprintf(w, "config.seed=%d\n", cfg.seed)

	base := readMem()

	pg, err := paged.OpenInMemory(ctx, paged.Config[string, float64]{
		Codec:       txn.NewStringCodec(),
		WeightCodec: txn.NewFloat64WeightCodec(),
	}, &paged.Options{PageCacheBytes: pageCacheBytes})
	if err != nil {
		return fmt.Errorf("open paged graph: %w", err)
	}
	g := pg.LPG()
	defer func() {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), closeTimeout)
		defer cancel()
		err = errors.Join(err, g.CloseCtx(cctx))
	}()
	stats, err := build(ctx, g, cfg)
	if err != nil {
		return fmt.Errorf("build: %w", err)
	}

	// Build-then-analyse workload: the graph is fully assembled above and
	// only read from here on.
	if err := ctx.Err(); err != nil {
		return err
	}

	fmt.Fprintf(w, "nodes.users=%d\n", stats.users)
	fmt.Fprintf(w, "edges.friend=%d\n", stats.friendEdges)

	built := readMem()
	fmt.Fprintf(w, "# build.elapsed=%s\n", stats.elapsed.Round(time.Microsecond))
	fmt.Fprintf(w, "# build.edge_rate=%.0f edges/s\n", rate(stats.friendEdges, stats.elapsed))
	fmt.Fprintf(w, "# mem.heap_alloc=%s\n", humanBytes(built.HeapAlloc))
	fmt.Fprintf(w, "# mem.heap_growth=%s\n", humanBytes(saturatingSub(built.HeapAlloc, base.HeapAlloc)))

	// One stored FRIEND relationship per friendship; the symmetric projection
	// is the undirected view every analytic below is defined on.
	projStart := time.Now()
	c, mapper, err := project(ctx, pg, stats.userIDs)
	if err != nil {
		return fmt.Errorf("project: %w", err)
	}
	defer c.Release()
	fmt.Fprintf(w, "# projection.elapsed=%s\n", time.Since(projStart).Round(time.Microsecond))

	if err := reportInfluence(ctx, w, c, mapper, stats.idComm, cfg); err != nil {
		return fmt.Errorf("influence: %w", err)
	}
	if err := reportCommunities(ctx, w, c); err != nil {
		return fmt.Errorf("communities: %w", err)
	}
	if err := reportRecommendations(ctx, w, g, c, mapper, stats, cfg); err != nil {
		return fmt.Errorf("recommendations: %w", err)
	}
	if err := reportStructure(ctx, w, c, mapper, stats); err != nil {
		return fmt.Errorf("structure: %w", err)
	}
	return nil
}

// buildStats reports the realised shape of a build (the BA draw means the
// edge total is not known until the graph is materialised) plus the
// wall-clock cost and the per-user community label.
//
// The community label is keyed by user id, NOT by NodeID: the store assigns
// node ids, so community[] is not indexed by NodeID. Resolving a NodeID back
// to its id (via the key index) and looking it up here is the correct,
// id-assignment-agnostic path.
type buildStats struct {
	idComm      map[string]int // user id -> planted community in [0,K)
	userIDs     []string       // every user id, in creation order
	seedUser    string         // the fixed user the FoF recommendation anchors on
	users       int
	friendEdges int
	seedComm    int // the seed user's community (community of node 0)
	elapsed     time.Duration
}

// build materialises the social network described by cfg into g. It lays
// down K per-community Barabási–Albert blocks (heavy-tailed degree within
// each community) and then a sparse bridge layer between communities,
// following the regime in the package doc comment. The build honours ctx
// cancellation on a periodic check.
func build(ctx context.Context, g *lpg.Graph[string, float64], cfg config) (buildStats, error) {
	//nolint:gosec // G404: a seeded math/rand is intentional here — the example
	// must reproduce a fixed social network for a given -seed; crypto/rand would
	// defeat the reproducibility the examples standard requires.
	rng := rand.New(rand.NewSource(cfg.seed))
	start := time.Now()

	sizes := communitySizes(cfg.users, cfg.communities)
	userIDs := make([]string, cfg.users)
	idComm := make(map[string]int, cfg.users)

	// First lay out every node so all FRIEND endpoints exist before any edge
	// references them, and so the community label is queryable.
	bounds := make([]int, cfg.communities+1) // bounds[k]..bounds[k+1) are block k's node indices
	idx := 0
	for k := 0; k < cfg.communities; k++ {
		bounds[k] = idx
		for j := 0; j < sizes[k]; j++ {
			if idx%checkEvery == 0 {
				if err := ctx.Err(); err != nil {
					return buildStats{}, err
				}
			}
			id := userID(idx)
			userIDs[idx] = id
			idComm[id] = k
			if err := addUser(g, id, realisticName(rng), k); err != nil {
				return buildStats{}, err
			}
			idx++
		}
	}
	bounds[cfg.communities] = idx

	// Per-community Barabási–Albert blocks: heavy-tailed intra-community
	// degree so a clear local hub (the first-born node) emerges per block.
	friendEdges := 0
	for k := 0; k < cfg.communities; k++ {
		n, err := buildBABlock(ctx, g, userIDs, bounds[k], bounds[k+1], cfg.m, rng)
		if err != nil {
			return buildStats{}, err
		}
		friendEdges += n
	}

	// Sparse bridge layer: a spanning path over the K blocks first (so the
	// whole graph is connected structurally), then the remaining bridges
	// between random distinct block pairs. Both kinds avoid touching the
	// seed user (node 0) and its direct friends, which makes the FoF
	// invariant a theorem.
	n, err := buildBridges(ctx, g, bounds, cfg, rng)
	if err != nil {
		return buildStats{}, err
	}
	friendEdges += n

	return buildStats{
		users:       cfg.users,
		friendEdges: friendEdges,
		idComm:      idComm,
		userIDs:     userIDs,
		seedUser:    userIDs[0],
		seedComm:    idComm[userIDs[0]],
		elapsed:     time.Since(start),
	}, nil
}

// checkEvery bounds how often the build polls ctx for cancellation: often
// enough that a cancelled large run stops promptly, rare enough that the
// check is free relative to the surrounding per-node work.
const checkEvery = 4096

// communitySizes splits total users into k blocks as evenly as possible:
// the first (total mod k) blocks get one extra user. Deterministic and
// independent of the RNG, so block boundaries are fixed by the scale knobs.
func communitySizes(total, k int) []int {
	sizes := make([]int, k)
	base, extra := total/k, total%k
	for i := range sizes {
		sizes[i] = base
		if i < extra {
			sizes[i]++
		}
	}
	return sizes
}

// buildBABlock grows a Barabási–Albert block over the node indices
// [lo, hi). The first m+1 nodes form a seed path (so every later node has m
// distinct existing targets), then each remaining node attaches to m
// distinct existing nodes drawn with probability proportional to current
// degree. Targets are sampled in O(1) amortised time by the
// redirection / edge-copying trick (Newman, Networks 2e §13): targetList
// records every edge endpoint, so a node appears in it exactly degree
// times and a uniform pick from it is a degree-proportional pick. Returns
// the number of FRIEND edges added in this block.
func buildBABlock(ctx context.Context, g *lpg.Graph[string, float64], ids []string, lo, hi, m int, rng *rand.Rand) (int, error) {
	size := hi - lo
	if size <= 1 {
		return 0, nil // a singleton block has no internal edges
	}
	// targetList holds endpoints of edges already placed in this block; two
	// entries per edge. Pre-sized to the eventual edge count: a seed path of
	// m edges plus m per non-seed node.
	targetList := make([]int, 0, 2*(m+m*(size-m)))
	edges := 0

	// Seed path over the first min(size, m+1) nodes guarantees the block is
	// connected and gives the BA process an initial degree distribution.
	seed := m + 1
	if seed > size {
		seed = size
	}
	for off := 1; off < seed; off++ {
		u, v := lo+off-1, lo+off
		if err := g.AddEdgeLabeled(ids[u], ids[v], 1, relFriend); err != nil {
			return 0, fmt.Errorf("AddEdgeLabeled seed %s-%s: %w", ids[u], ids[v], err)
		}
		targetList = append(targetList, u, v)
		edges++
	}

	// Each remaining node attaches to m distinct existing nodes, chosen
	// degree-proportionally via the target list. The chosen targets are kept
	// in a slice (with a small membership set for the distinctness check) and
	// added in draw order: a Go map's iteration order is randomised per
	// range, so draining a set would make the edge-insertion order — and thus
	// every later target-list draw — non-reproducible. Slice order is fixed
	// by the seeded RNG, which is exactly the determinism the standard needs.
	chosen := make([]int, 0, m)
	inChosen := make(map[int]struct{}, m)
	for off := seed; off < size; off++ {
		if off%checkEvery == 0 {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		v := lo + off
		chosen = chosen[:0]
		clear(inChosen)
		for len(chosen) < m {
			u := targetList[rng.Intn(len(targetList))]
			if u == v {
				continue // never expected (v is not yet in the list), but cheap insurance
			}
			if _, dup := inChosen[u]; dup {
				continue
			}
			inChosen[u] = struct{}{}
			chosen = append(chosen, u)
		}
		for _, u := range chosen {
			if err := g.AddEdgeLabeled(ids[u], ids[v], 1, relFriend); err != nil {
				return 0, fmt.Errorf("AddEdgeLabeled BA %s-%s: %w", ids[u], ids[v], err)
			}
			targetList = append(targetList, u, v)
			edges++
		}
	}
	return edges, nil
}

// buildBridges adds the inter-community bridge layer described by cfg: a
// spanning path over the K blocks (block k ↔ block k+1) so the whole graph
// is connected, then the remaining bridges between random distinct block
// pairs. Every bridge endpoint is drawn to avoid the seed user (node 0) and
// its direct friends, so a friend-of-friend walk from the seed user never
// crosses a community boundary — making "every FoF candidate is in the seed
// user's community" a theorem of the construction. A bridge whose endpoint
// pair is already linked (in either direction) is skipped rather than stored
// as a parallel FRIEND relationship. Returns the number of bridge edges
// added.
//
// The seed user (node 0) is the first-born hub of community 0; its direct
// friends are the highest-degree members of that community. Excluding them
// as bridge endpoints is cheap: a block of size s has s − (1 + deg(node 0))
// eligible members, and validate guarantees s ≥ m+1.
func buildBridges(ctx context.Context, g *lpg.Graph[string, float64], bounds []int, cfg config, rng *rand.Rand) (int, error) {
	k := cfg.communities
	// Endpoints that a bridge must not touch: the seed user and its direct
	// friends, all of which live in community 0. A friend is linked by one
	// stored relationship in either direction, so the undirected Cypher
	// pattern collects both the out- and the in-neighbours. Tracked by string
	// id so no NodeID conversion is needed.
	forbidden, err := seedNeighbourhood(ctx, g, userID(0))
	if err != nil {
		return 0, err
	}

	pick := func(block int) (int, bool) {
		lo, hi := bounds[block], bounds[block+1]
		for attempt := 0; attempt < hi-lo; attempt++ {
			n := lo + rng.Intn(hi-lo)
			if _, bad := forbidden[userID(n)]; bad {
				continue
			}
			return n, true
		}
		return 0, false // every member forbidden (only possible for a tiny block 0)
	}

	addBridge := func(a, b int) (bool, error) {
		ua, oka := pick(a)
		ub, okb := pick(b)
		if !oka || !okb {
			return false, nil // skip a bridge we cannot place without touching the seed neighbourhood
		}
		sa, sb := userID(ua), userID(ub)
		for _, p := range [2][2]string{{sa, sb}, {sb, sa}} {
			linked, err := g.HasEdge(ctx, p[0], p[1])
			if err != nil {
				return false, fmt.Errorf("HasEdge %s-%s: %w", p[0], p[1], err)
			}
			if linked {
				return false, nil // the pair is already friends; one relationship per friendship
			}
		}
		return true, g.AddEdgeLabeled(sa, sb, 1, relFriend)
	}

	edges := 0
	// Spanning path: connects every community into one component.
	for b := 0; b < k-1; b++ {
		added, err := addBridge(b, b+1)
		if err != nil {
			return 0, fmt.Errorf("AddEdgeLabeled spanning bridge %d-%d: %w", b, b+1, err)
		}
		if added {
			edges++
		}
	}
	// Remaining bridges between random distinct block pairs.
	for added := k - 1; added < cfg.bridges; added++ {
		if added%checkEvery == 0 {
			if err := ctx.Err(); err != nil {
				return 0, err
			}
		}
		a := rng.Intn(k)
		b := rng.Intn(k - 1)
		if b >= a {
			b++ // map to a distinct block in [0,k) \ {a}
		}
		added, err := addBridge(a, b)
		if err != nil {
			return 0, fmt.Errorf("AddEdgeLabeled bridge %d-%d: %w", a, b, err)
		}
		if added {
			edges++
		}
	}
	return edges, nil
}

// seedNeighbourhood returns the set of user ids a bridge must not touch: seed
// itself and every user linked to it by a FRIEND relationship in either
// direction, read with one undirected Cypher pattern.
func seedNeighbourhood(ctx context.Context, g *lpg.Graph[string, float64], seed string) (map[string]struct{}, error) {
	res, err := cypher.NewEngine(g).Run(ctx,
		"MATCH (:"+labelUser+" {"+propID+": $id})-[:"+relFriend+"]-(f:"+labelUser+") RETURN f."+propID+" AS id",
		map[string]expr.Value{"id": expr.StringValue(seed)})
	if err != nil {
		return nil, fmt.Errorf("seed neighbourhood: %w", err)
	}
	defer func() { _ = res.Close() }() // a Close error after a full read carries nothing Err does not
	out := map[string]struct{}{seed: {}}
	for res.Next() {
		id, ok := res.Record()["id"].(expr.StringValue)
		if !ok {
			return nil, fmt.Errorf("seed neighbourhood: column id is %T, want expr.StringValue", res.Record()["id"])
		}
		out[string(id)] = struct{}{}
	}
	if err := res.Err(); err != nil {
		return nil, fmt.Errorf("seed neighbourhood: %w", err)
	}
	return out, nil
}

// keyIndex resolves the store's node ids to user ids and back: the CSR the
// analytics run over is indexed by store node id.
type keyIndex struct {
	ids  map[string]graph.NodeID
	keys map[graph.NodeID]string
}

// Lookup returns the store node id of user key.
func (k *keyIndex) Lookup(key string) (graph.NodeID, bool) {
	id, ok := k.ids[key]
	return id, ok
}

// Resolve returns the user id of store node id.
func (k *keyIndex) Resolve(id graph.NodeID) (string, bool) {
	key, ok := k.keys[id]
	return key, ok
}

// project pins one read snapshot of pg, projects it into the symmetric CSR
// the analytics run over — the outgoing projection (storecsr.Build), then its
// symmetric form (CSR.BuildSymmetricBudget), both charged to an account of
// the store's shared memory budget — and builds the key index for users from
// the same snapshot. The caller releases the CSR (CSR.Release).
func project(ctx context.Context, pg *paged.Graph[string, float64], users []string) (*csr.CSR[float64], *keyIndex, error) {
	acct, err := pg.SharedMemoryBudget().Account(projectionAccount)
	if err != nil {
		return nil, nil, fmt.Errorf("memory account: %w", err)
	}
	snap := pg.BeginRead()
	defer pg.EndRead(snap)
	v, ok := pg.PagedView(snap).(*paged.ReadView[string, float64])
	if !ok {
		return nil, nil, fmt.Errorf("paged view: unexpected type %T", pg.PagedView(snap))
	}
	codec := txn.NewFloat64WeightCodec()
	out, err := storecsr.Build(ctx, storecsr.Source[float64]{
		Kernel:   pg.Kernel(),
		Snapshot: v.PagedSnapshot(),
		Decode: func(enc []byte) (float64, error) {
			w, _, err := codec.Decode(enc)
			return w, err
		},
	}, storecsr.Filter{}, acct)
	if err != nil {
		return nil, nil, err
	}
	sym, err := out.BuildSymmetricBudget(acct)
	out.Release()
	if err != nil {
		return nil, nil, err
	}
	idx := &keyIndex{ids: make(map[string]graph.NodeID, len(users)), keys: make(map[graph.NodeID]string, len(users))}
	for i, key := range users {
		if i%checkEvery == 0 {
			if err := ctx.Err(); err != nil {
				sym.Release()
				return nil, nil, err
			}
		}
		id, ok, err := v.NodeIDOf(ctx, key)
		if err != nil || !ok {
			sym.Release()
			return nil, nil, errors.Join(fmt.Errorf("node id of %q: present=%t", key, ok), err)
		}
		idx.ids[key], idx.keys[id] = id, key
	}
	return sym, idx, nil
}

// userID renders user index i as a stable, zero-padded id. Creation order
// (the index) is the identity, so the id is reproducible for a fixed scale.
func userID(i int) string {
	return fmt.Sprintf("u%07d", i)
}

// addUser adds a single :User node carrying its id, a realistic name, and
// its planted community label (so the community is queryable and the
// recommendation walk can verify the same-community invariant).
func addUser(g *lpg.Graph[string, float64], id, name string, comm int) error {
	if err := g.AddNode(id); err != nil {
		return fmt.Errorf("AddNode %s: %w", id, err)
	}
	if err := g.SetNodeLabel(id, labelUser); err != nil {
		return fmt.Errorf("SetNodeLabel %s: %w", id, err)
	}
	if err := g.SetNodeProperty(id, propID, lpg.StringValue(id)); err != nil {
		return fmt.Errorf("SetNodeProperty id %s: %w", id, err)
	}
	if err := g.SetNodeProperty(id, propName, lpg.StringValue(name)); err != nil {
		return fmt.Errorf("SetNodeProperty name %s: %w", id, err)
	}
	if err := g.SetNodeProperty(id, propCommunity, lpg.Int64Value(int64(comm))); err != nil {
		return fmt.Errorf("SetNodeProperty community %s: %w", id, err)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Stage 1 — PageRank influence ranking
// ─────────────────────────────────────────────────────────────────────────────

// reportInfluence ranks users by PageRank over the CSR snapshot and reports
// the top-k influencer ids as deterministic facts, with the score and
// timing as telemetry. PageRank scores are floats whose exact values are
// volatile across machines, so the pinnable fact is the ranked identity of
// the top-k (id tiebreak) plus the count of distinct communities they span:
// because the topology grows one BA hub per community, a clean influencer
// set with several communities represented is the expected, separable
// result.
func reportInfluence(ctx context.Context, w io.Writer, c *csr.CSR[float64], mapper *keyIndex, idComm map[string]int, cfg config) error {
	start := time.Now()
	ranks, iters, err := centrality.PageRankCtx(ctx, c, centrality.DefaultPageRankOptions())
	if err != nil {
		return fmt.Errorf("pagerank: %w", err)
	}
	elapsed := time.Since(start)

	type ranked struct {
		id   string
		comm int
		rank float64
	}
	// Store node ids start at 1 and MaxNodeID() is the high-water plus one, so
	// the id range holds slots that are no user: resolve each id back to its
	// user id and look its community up by id (never index a per-node slice
	// by NodeID). ranks is NodeID-indexed and safe to index by id directly.
	ordered := make([]ranked, 0, len(idComm))
	for id := graph.NodeID(0); id < c.MaxNodeID(); id++ {
		name, ok := mapper.Resolve(id)
		if !ok {
			continue // no user at this id (id 0 is reserved)
		}
		ordered = append(ordered, ranked{name, idComm[name], ranks[id]})
	}
	// Descending rank, id tiebreak, so the top-k is byte-stable despite
	// equal-score hubs across communities.
	sort.Slice(ordered, func(i, j int) bool {
		if ordered[i].rank != ordered[j].rank {
			return ordered[i].rank > ordered[j].rank
		}
		return ordered[i].id < ordered[j].id
	})

	limit := cfg.topK
	if limit > len(ordered) {
		limit = len(ordered)
	}
	spanned := map[int]struct{}{}
	for i := 0; i < limit; i++ {
		fmt.Fprintf(w, "influence.rank.%d=%s\n", i+1, ordered[i].id)
		spanned[ordered[i].comm] = struct{}{}
	}
	fmt.Fprintf(w, "influence.communities_spanned=%d\n", len(spanned))

	fmt.Fprintf(w, "# influence.pagerank.elapsed=%s\n", elapsed.Round(time.Microsecond))
	fmt.Fprintf(w, "# influence.pagerank.iterations=%d\n", iters)
	for i := 0; i < limit; i++ {
		fmt.Fprintf(w, "# influence.rank.%d.score=%.6f\n", i+1, ordered[i].rank)
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Stage 2 — Leiden community detection
// ─────────────────────────────────────────────────────────────────────────────

// reportCommunities runs Leiden over the CSR snapshot and reports the
// recovered community count and the Newman modularity Q as deterministic
// facts, with the detect timing as telemetry. Leiden's output is
// deterministic for a fixed input, but its community ids are arbitrary
// integers, so the report pins the count and rounds Q to two decimals; the
// regression test asserts a count band and a Q lower bound (≥ 0.55 at the
// default) rather than an exact float, surviving an internal change that
// preserves partition quality.
func reportCommunities(ctx context.Context, w io.Writer, c *csr.CSR[float64]) error {
	start := time.Now()
	part, err := community.LeidenCtx(ctx, c, community.DefaultLeidenOptions())
	if err != nil {
		return fmt.Errorf("leiden: %w", err)
	}
	elapsed := time.Since(start)

	q := computeModularity(c, part)
	fmt.Fprintf(w, "communities.found=%d\n", part.NumCommunities)
	fmt.Fprintf(w, "communities.modularity=%.2f\n", q)

	fmt.Fprintf(w, "# communities.leiden.elapsed=%s\n", elapsed.Round(time.Microsecond))
	fmt.Fprintf(w, "# communities.modularity_exact=%.6f\n", q)
	return nil
}

// computeModularity returns the Newman modularity Q of partition part over
// the symmetric (undirected), unweighted projection c, using the per-community form
//
//	Q = Σ_c [ L_c/m − (D_c/2m)² ]
//
// where m is the edge count, L_c the number of edges with both endpoints in
// community c (counted once), and D_c the summed degree of community c
// (Newman & Girvan, Phys. Rev. E 69, 026113, 2004). The symmetric CSR holds
// each stored relationship as two directed entries, so m is the total directed entry
// count halved and L_c counts only the u<v direction of an intra-community
// adjacency. NodeID slots that hold no node (community -1: the reserved id 0
// and any id hole) are skipped. Runs in O(V + E). Mirrors example 09's computeModularity, adapted
// to the int64 edge-weight type used here.
func computeModularity(c *csr.CSR[float64], part community.Partition) float64 {
	offsets := c.VerticesSlice() // len == MaxNodeID()+1
	edges := c.EdgesSlice()
	maxID := c.MaxNodeID()

	twoM := len(edges) // each stored relationship contributes two directed entries
	if twoM == 0 {
		return 0
	}
	m := float64(twoM) / 2

	lc := make([]int, part.NumCommunities)    // intra edges per community (u<v)
	dc := make([]uint64, part.NumCommunities) // summed degree per community
	// Iterate NodeIDs directly (no int conversions): offsets/edges/Community
	// are all indexable by NodeID, and NodeIDs compare directly for the u<v
	// once-per-undirected-pair guard.
	for u := graph.NodeID(0); u < maxID; u++ {
		cu := part.Community[u]
		if cu < 0 {
			continue // no node at this id
		}
		dc[cu] += offsets[u+1] - offsets[u]
		for e := offsets[u]; e < offsets[u+1]; e++ {
			v := edges[e]
			if v <= u {
				continue // count each undirected pair once
			}
			if part.Community[v] == cu {
				lc[cu]++
			}
		}
	}

	q := 0.0
	for cid := 0; cid < part.NumCommunities; cid++ {
		frac := float64(dc[cid]) / (2 * m)
		q += float64(lc[cid])/m - frac*frac
	}
	return q
}

// ─────────────────────────────────────────────────────────────────────────────
// Stage 3 — Friend-of-friend recommendation
// ─────────────────────────────────────────────────────────────────────────────

// fofQuery is the friend-of-friend recommendation as an undirected Cypher
// pattern. Each friendship is stored once, in one direction, so the pattern
// -[:FRIEND]- (no arrow) is what reaches a friend whichever way the
// relationship was stored. count(*) counts the (s)-(f)-(c) paths, which is
// the number of mutual friends; the ORDER BY makes the ranking byte-stable.
const fofQuery = "MATCH (s:User {id: $id})-[:FRIEND]-(f:User)-[:FRIEND]-(c:User) " +
	"WHERE c <> s AND NOT (s)-[:FRIEND]-(c) " +
	"RETURN c.id AS id, count(*) AS shared ORDER BY shared DESC, id ASC"

// reportRecommendations runs the friend-of-friend recommendation for the
// fixed seed user as the undirected Cypher query fofQuery and reports the
// deterministic result: the number of distinct candidates, whether every
// candidate lies in the seed user's community (a theorem of the construction
// — the seed user is placed away from any bridge), and the top
// recommendation by shared-friend count. The query result is cross-checked
// against friendsOfFriends, an independent walk over the symmetric CSR
// projection c; any difference is returned as an error. The query timing is
// telemetry.
func reportRecommendations(ctx context.Context, w io.Writer, g *lpg.Graph[string, float64], c *csr.CSR[float64], mapper *keyIndex, stats buildStats, cfg config) error {
	eng := cypher.NewEngine(g)
	start := time.Now()
	recs, err := queryFriendsOfFriends(ctx, eng, stats.seedUser)
	if err != nil {
		return err
	}
	elapsed := time.Since(start)

	oracle, err := friendsOfFriends(c, mapper, stats.seedUser)
	if err != nil {
		return err
	}
	if !slices.Equal(recs, oracle) {
		return fmt.Errorf("friend-of-friend mismatch: cypher returned %d candidates, the symmetric-CSR walk %d — module bug", len(recs), len(oracle))
	}

	allSameComm := true
	for _, r := range recs {
		// Community is keyed by user id (NodeIDs are store-assigned), so the
		// check is a plain map lookup.
		if stats.idComm[r.id] != stats.seedComm {
			allSameComm = false
			break
		}
	}

	fmt.Fprintf(w, "fof.seed_user=%s\n", stats.seedUser)
	fmt.Fprintf(w, "fof.candidates=%d\n", len(recs))
	fmt.Fprintf(w, "fof.all_same_community=%t\n", allSameComm)
	if len(recs) > 0 {
		fmt.Fprintf(w, "fof.top=%s\n", recs[0].id)
		fmt.Fprintf(w, "fof.top_shared=%d\n", recs[0].shared)
	}

	fmt.Fprintf(w, "# fof.walk.elapsed=%s\n", elapsed.Round(time.Microsecond))
	limit := cfg.topK
	if limit > len(recs) {
		limit = len(recs)
	}
	for i := 0; i < limit; i++ {
		fmt.Fprintf(w, "# fof.rank.%d=%s shared=%d\n", i+1, recs[i].id, recs[i].shared)
	}
	return nil
}

// recommendation is a friend-of-friend candidate and the number of mutual
// friends it shares with the seed user (the strength of the suggestion).
type recommendation struct {
	id     string
	shared int
}

// queryFriendsOfFriends runs fofQuery for src and returns the candidates in
// the query's order: shared-friend count descending, then id ascending.
func queryFriendsOfFriends(ctx context.Context, eng *cypher.Engine, src string) ([]recommendation, error) {
	res, err := eng.Run(ctx, fofQuery, map[string]expr.Value{"id": expr.StringValue(src)})
	if err != nil {
		return nil, fmt.Errorf("fof query: %w", err)
	}
	defer func() { _ = res.Close() }() // a Close error after a full read carries nothing Err does not

	var out []recommendation
	for res.Next() {
		rec := res.Record()
		id, ok := rec["id"].(expr.StringValue)
		if !ok {
			return nil, fmt.Errorf("fof query: column id is %T, want expr.StringValue", rec["id"])
		}
		shared, ok := rec["shared"].(expr.IntegerValue)
		if !ok {
			return nil, fmt.Errorf("fof query: column shared is %T, want expr.IntegerValue", rec["shared"])
		}
		out = append(out, recommendation{id: string(id), shared: int(shared)})
	}
	if err := res.Err(); err != nil {
		return nil, fmt.Errorf("fof query: %w", err)
	}
	return out, nil
}

// friendsOfFriends returns users two hops from src that are not already
// direct friends, ranked by the number of mutual friends (descending) then
// id (ascending) so the ordering is byte-stable despite equal counts. It
// walks the symmetric CSR projection c, where each stored FRIEND
// relationship is one entry at each endpoint, so it shares no code with the
// Cypher engine and serves as the independent oracle for fofQuery: each
// (src, f, w) path through two relationships counts once, exactly as the
// query's count(*) does.
func friendsOfFriends(c *csr.CSR[float64], mapper *keyIndex, src string) ([]recommendation, error) {
	srcID, ok := mapper.Lookup(src)
	if !ok {
		return nil, fmt.Errorf("fof oracle: seed user %q not interned", src)
	}
	direct := map[graph.NodeID]bool{srcID: true}
	for v := range c.NeighboursByID(srcID) {
		direct[v] = true
	}
	shared := map[graph.NodeID]int{}
	for v := range c.NeighboursByID(srcID) {
		for x := range c.NeighboursByID(v) {
			if direct[x] {
				continue
			}
			shared[x]++
		}
	}
	out := make([]recommendation, 0, len(shared))
	for id, n := range shared {
		key, ok := mapper.Resolve(id)
		if !ok {
			return nil, fmt.Errorf("fof oracle: unresolved node id %d", id)
		}
		out = append(out, recommendation{key, n})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].shared != out[j].shared {
			return out[i].shared > out[j].shared
		}
		return out[i].id < out[j].id
	})
	return out, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Stage 4 — Structural analytics (k-core, triangles, diameter, reachability)
// ─────────────────────────────────────────────────────────────────────────────

// tcLiveCap bounds the live-node count at which the O(V^2)-memory transitive
// closure is materialised. TransitiveClosure allocates a live*live bit-matrix
// (live=20000 -> ~50 MiB); above the cap the reachability fact is served by the
// O(V+E) BFS ground truth instead and the closure is skipped with a telemetry
// note. The small default and the regression test stay well under the cap, so
// the closure is always exercised there.
const tcLiveCap = 20000

// reportStructure runs four read-only structural analytics over the immutable
// CSR snapshot and reports their deterministic integer facts, with per-analysis
// wall-clock and allocation counts as telemetry:
//
//   - k-core decomposition ([search.KCore]): the graph degeneracy (the largest
//     k for which a non-empty k-core exists) and the size of that densest core.
//   - triangle counting ([search.CountTriangles]): the global triangle total,
//     the number of connected triples, and the global clustering coefficient
//     (transitivity) 3*triangles/triples.
//   - diameter ([search.Diameter]): the 2-sweep lower bound and iFUB upper
//     bound on the longest shortest path — the small-world evidence.
//   - reachability ([search.TransitiveClosure]): the size of the set reachable
//     from the seed user, and whether the whole graph is reachable from it.
//
// Every analytic is cross-checked against an independent computation so a wrong
// module result surfaces as a returned error rather than a silently-wrong fact:
// the serial triangle total must equal the parallel one and three times the
// per-node total; the reported diameter upper bound must not fall below an
// observed shortest-path length (the seed user's eccentricity); and the
// transitive-closure reachable count must equal the BFS reachable count.
func reportStructure(ctx context.Context, w io.Writer, c *csr.CSR[float64], mapper *keyIndex, stats buildStats) error {
	live := c.LiveNodes() // sorted NodeIDs with >=1 incident edge; excludes empty id slots
	liveCount := len(live)
	verts := c.VerticesSlice() // CSR row offsets: a vertex degree is the gap between consecutive offsets

	// ── k-core decomposition ────────────────────────────────────────────────
	m0 := heapObjects()
	t0 := time.Now()
	core, err := search.KCoreCtx(ctx, c)
	if err != nil {
		return fmt.Errorf("kcore: %w", err)
	}
	kcoreElapsed := time.Since(t0)
	kcoreAllocs := heapObjects() - m0

	// core is NodeID-indexed (len == MaxNodeID, which counts the reserved id 0);
	// iterate only live nodes so empty id slots (coreness 0) cannot skew the
	// maximum or the count. degeneracy = max coreness; coreSize = the number of
	// vertices whose coreness equals it — the maximal (densest) k-core.
	degeneracy := 0
	maxDegree := uint64(0)
	for _, id := range live {
		if core[id] > degeneracy {
			degeneracy = core[id]
		}
		if d := verts[id+1] - verts[id]; d > maxDegree {
			maxDegree = d
		}
	}
	coreSize := 0
	for _, id := range live {
		if core[id] >= degeneracy {
			coreSize++
		}
	}
	// Invariants: degeneracy cannot exceed the maximum degree, and a non-empty
	// k-core needs at least k+1 vertices and at most every live vertex.
	if uint64(degeneracy) > maxDegree {
		return fmt.Errorf("k-core degeneracy %d exceeds max degree %d", degeneracy, maxDegree)
	}
	if coreSize < degeneracy+1 || coreSize > liveCount {
		return fmt.Errorf("k-core size %d outside [%d,%d]", coreSize, degeneracy+1, liveCount)
	}
	fmt.Fprintf(w, "core.degeneracy=%d\n", degeneracy)
	fmt.Fprintf(w, "core.size=%d\n", coreSize)
	fmt.Fprintf(w, "# core.kcore.elapsed=%s\n", kcoreElapsed.Round(time.Microsecond))
	fmt.Fprintf(w, "# core.kcore.allocs=%d\n", kcoreAllocs)

	// ── triangle count and clustering coefficient ────────────────────────────
	m0 = heapObjects()
	t0 = time.Now()
	triangles, perNode, err := search.CountTrianglesCtx(ctx, c)
	if err != nil {
		return fmt.Errorf("triangles: %w", err)
	}
	triElapsed := time.Since(t0)
	triAllocs := heapObjects() - m0

	// Cross-check against the parallel implementation (documented bit-identical)
	// and against the per-node totals (each triangle is tallied at its three
	// vertices, so the per-node sum is exactly 3*total).
	parTotal, _, err := search.CountTrianglesParallelCtx(ctx, c, 0) // 0 -> GOMAXPROCS workers
	if err != nil {
		return fmt.Errorf("triangles (parallel): %w", err)
	}
	if parTotal != triangles {
		return fmt.Errorf("CountTrianglesParallel total %d != serial total %d", parTotal, triangles)
	}
	var perSum int64
	for _, id := range live {
		perSum += perNode[id]
	}
	if perSum != 3*triangles {
		return fmt.Errorf("per-node triangle sum %d != 3*total %d", perSum, 3*triangles)
	}
	// Connected triples (wedges): sum_v C(deg(v),2). The global clustering
	// coefficient (transitivity) is 3*triangles/triples.
	var triples int64
	for _, id := range live {
		d := int64(verts[id+1] - verts[id]) //nolint:gosec // G115: a vertex degree (offset delta) is a small non-negative count, never near int64 range
		triples += d * (d - 1) / 2
	}
	clustering := 0.0
	if triples > 0 {
		clustering = 3 * float64(triangles) / float64(triples)
	}
	fmt.Fprintf(w, "triangles.total=%d\n", triangles)
	fmt.Fprintf(w, "triangles.triples=%d\n", triples)
	fmt.Fprintf(w, "triangles.clustering=%.2f\n", clustering)
	fmt.Fprintf(w, "# triangles.count.elapsed=%s\n", triElapsed.Round(time.Microsecond))
	fmt.Fprintf(w, "# triangles.count.allocs=%d\n", triAllocs)
	fmt.Fprintf(w, "# triangles.clustering_exact=%.6f\n", clustering)

	// ── diameter (small-world evidence) ──────────────────────────────────────
	m0 = heapObjects()
	t0 = time.Now()
	lo, hi, exact, err := search.DiameterCtx(ctx, c)
	if err != nil {
		return fmt.Errorf("diameter: %w", err)
	}
	diamElapsed := time.Since(t0)
	diamAllocs := heapObjects() - m0
	if lo > hi {
		return fmt.Errorf("diameter lower bound %d exceeds upper bound %d", lo, hi)
	}

	// ── reachability from the seed user ──────────────────────────────────────
	seedID, ok := mapper.Lookup(stats.seedUser)
	if !ok {
		return fmt.Errorf("seed user %q has no NodeID", stats.seedUser)
	}
	// BFS ground truth: the reachable set from the seed and the seed's
	// eccentricity (the longest shortest path leaving it). The eccentricity is a
	// lower bound on the diameter, so it catches an under-reported upper bound.
	bfsReach, seedEcc := 0, 0
	if err := search.BFSCtx(ctx, c, seedID, func(_ graph.NodeID, depth int) bool {
		bfsReach++
		if depth > seedEcc {
			seedEcc = depth
		}
		return true
	}); err != nil {
		return fmt.Errorf("bfs: %w", err)
	}
	if hi < seedEcc {
		return fmt.Errorf("diameter upper bound %d below observed shortest path %d (seed eccentricity)", hi, seedEcc)
	}
	fmt.Fprintf(w, "diameter.lo=%d\n", lo)
	fmt.Fprintf(w, "diameter.hi=%d\n", hi)
	fmt.Fprintf(w, "diameter.exact=%t\n", exact)
	fmt.Fprintf(w, "# diameter.elapsed=%s\n", diamElapsed.Round(time.Microsecond))
	fmt.Fprintf(w, "# diameter.allocs=%d\n", diamAllocs)
	fmt.Fprintf(w, "# diameter.seed_ecc=%d\n", seedEcc)

	// TransitiveClosure serves the reachability fact when the live-node count is
	// within the O(V^2)-memory budget; above tcLiveCap the BFS count above is the
	// fact and the closure is skipped. When both run, the closure count MUST
	// equal the BFS count — a direct correctness cross-check on the closure.
	reach, method := bfsReach, "bfs"
	if liveCount <= tcLiveCap {
		m0 = heapObjects()
		t0 = time.Now()
		tc, err := search.TransitiveClosureCtx(ctx, c)
		if err != nil {
			return fmt.Errorf("transitive closure: %w", err)
		}
		tcElapsed := time.Since(t0)
		tcAllocs := heapObjects() - m0
		tcReach := 0
		for _, id := range live {
			if tc.Reachable(seedID, id) {
				tcReach++
			}
		}
		if tcReach != bfsReach {
			return fmt.Errorf("TransitiveClosure reachable %d != BFS reachable %d from seed", tcReach, bfsReach)
		}
		reach, method = tcReach, "tc"
		fmt.Fprintf(w, "# reach.tc.elapsed=%s\n", tcElapsed.Round(time.Microsecond))
		fmt.Fprintf(w, "# reach.tc.allocs=%d\n", tcAllocs)
	} else {
		fmt.Fprintf(w, "# reach.tc=skipped (live=%d > cap=%d, O(V^2) matrix)\n", liveCount, tcLiveCap)
	}
	fmt.Fprintf(w, "reach.from_seed=%d\n", reach)
	fmt.Fprintf(w, "reach.fully_connected=%t\n", reach == liveCount)
	fmt.Fprintf(w, "# reach.method=%s\n", method)
	return nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Telemetry helpers (copied from the reference example 26).
// ─────────────────────────────────────────────────────────────────────────────

// readMem returns a memory snapshot after forcing a GC so HeapAlloc
// reflects live (reachable) bytes rather than floating garbage.
func readMem() runtime.MemStats {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m
}

// heapObjects returns the process-cumulative count of heap objects allocated
// so far (runtime.MemStats.Mallocs). It is monotonic and unaffected by GC (a
// collection increments Frees, never decrements Mallocs), so the delta across
// an operation is that operation's heap-allocation count — the per-analysis
// "allocs" telemetry. Deliberately no forced GC here (unlike readMem): the
// measurement is a count of allocations, not a live-heap sample.
func heapObjects() uint64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.Mallocs
}

// rate returns count/elapsed in units per second, or 0 for a zero-length
// interval.
func rate(count int, elapsed time.Duration) float64 {
	if elapsed <= 0 {
		return 0
	}
	return float64(count) / elapsed.Seconds()
}

// saturatingSub returns a−b, clamped to 0 when b > a (GC between the two
// snapshots can leave the later HeapAlloc below the earlier one).
func saturatingSub(a, b uint64) uint64 {
	if a < b {
		return 0
	}
	return a - b
}

// humanBytes formats a byte count with a binary (KiB/MiB/GiB) suffix.
func humanBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.2f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// ─────────────────────────────────────────────────────────────────────────────
// Realistic-data word lists. Fixed so the dataset is reproducible.
// ─────────────────────────────────────────────────────────────────────────────

// realisticName assembles a plausible "First Last" personal name from fixed
// word lists. Names are intentionally allowed to repeat — the unique key is
// the id, not the name, which mirrors reality.
func realisticName(rng *rand.Rand) string {
	return firstNames[rng.Intn(len(firstNames))] + " " + lastNames[rng.Intn(len(lastNames))]
}

var firstNames = []string{
	"Olivia", "Liam", "Emma", "Noah", "Ava", "Oliver", "Sophia", "Elijah",
	"Isabella", "James", "Mia", "Lucas", "Charlotte", "Mateo", "Amelia",
	"Ethan", "Harper", "Leo", "Evelyn", "Sebastian", "Abigail", "Daniel",
	"Emily", "Henry", "Ella", "Alexander", "Scarlett", "Jack", "Aria",
	"Benjamin", "Camila", "Theodore", "Luna", "Samuel", "Chloe", "David",
	"Sofia", "Joseph", "Layla", "Carter", "Nora", "Wyatt", "Zoe", "Julian",
	"Mila", "Levi", "Aurora", "Gabriel", "Hannah", "Anthony",
}

var lastNames = []string{
	"Smith", "Johnson", "Williams", "Brown", "Jones", "Garcia", "Miller",
	"Davis", "Rodriguez", "Martinez", "Hernandez", "Lopez", "Gonzalez",
	"Wilson", "Anderson", "Thomas", "Taylor", "Moore", "Jackson", "Martin",
	"Lee", "Perez", "Thompson", "White", "Harris", "Sanchez", "Clark",
	"Ramirez", "Lewis", "Robinson", "Walker", "Young", "Allen", "King",
	"Wright", "Scott", "Torres", "Nguyen", "Hill", "Flores", "Green",
	"Adams", "Nelson", "Baker", "Hall", "Rivera", "Campbell", "Mitchell",
	"Carter", "Roberts",
}
