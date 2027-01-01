"""Compute GoGraph's external algorithm goldens with networkx, scipy and numpy.

Regenerate, from the module root (emitcorpus is needed only after a change of
the manifest or of an oracle generator):

    python3 -m venv <dir>
    <dir>/bin/python -m pip install networkx==3.2.1 scipy==1.13.1 numpy==2.0.2
    go run ./internal/testfw/golden/emitcorpus
    <dir>/bin/python -I internal/testfw/golden/gen/nx_goldens.py \
        --corpus internal/testfw/golden/testdata/corpus \
        --out internal/testfw/golden/testdata

python -I ignores the per-user site directory, so libraries installed there are
not seen: use a virtual environment. The script exits 2 unless networkx 3.2.1,
scipy 1.13.1 and numpy 2.0.2 are importable. Two runs write byte-identical
files. Tests never run it: they read the JSON it writes, one file per manifest
entry, in the schema of package internal/testfw/golden.

Alignment conventions (each verified by executing networkx 3.2.1):

* Nodes. A graph gets every declared node; ids listed in "ghosts" are unused
  slots and get none. PageRank, Katz and eigenvector centrality score live nodes
  (with an incident arc) only, so their graphs hold live nodes only and every
  other id scores 0. The personalised PageRank graph also holds its source.
* Parallel arcs. networkx DiGraph.add_edge overwrites, so shortest paths use an
  explicit collapse to the minimum weight and maximum flow one to the summed
  capacity. PageRank, eigenvector, Katz, blocks, Euler trails, spanning trees and
  modularity count parallel arcs, on multigraphs.
* Undirected families read each arc as one undirected edge; GoGraph runs on the
  symmetric projection of the same arcs.
* Negative cycles. floyd_warshall does not detect them; the verdict comes from
  negative_edge_cycle. Bellman-Ford reports one only when reachable from the
  source.
* Betweenness is unnormalised. networkx counts unordered pairs on an undirected
  graph: GoGraph on the symmetric projection equals 2 x "undirected". networkx
  ignores parallel edges, so the corpus holds simple graphs.
* Closeness and harmonic centrality are incoming in networkx and outgoing in
  GoGraph: the graph is reversed. The harmonic score is divided by n - 1.
* PageRank: networkx multiplies tol by n; weight=None counts multiplicity;
  dangling mass is uniform, or goes to the source when personalised.
* Eigenvector centrality: eigenvector_centrality_numpy (the iterative form
  refuses multigraphs), on strongly connected graphs only.
* Katz: GoGraph's attenuation is the parameter "alpha"; katz_centrality_numpy
  refuses multigraphs, for which the linear system is solved with numpy.
* Euler: nodes without an arc are removed, because networkx counts them against
  connectivity; a graph without arcs has no trail in GoGraph.
* k-core: core_number of a loop-free DiGraph (in-degree + out-degree) equals
  GoGraph's coreness of the symmetric projection.
* Diameter: that of the component of the lowest live id.
* Minimum-cost flow: two linear programs (maximum value, then minimum cost at
  that value); simple networks are checked against max_flow_min_cost.
* Modularity: resolution 1, on loop-free graphs, for the partition stored in
  "labels"; "louvain_q" is reported for comparison only.
"""

import argparse
import hashlib
import json
import math
import os
import pathlib
import sys

# One BLAS thread: a parallel reduction could change the last bit between runs.
for _name in ("OPENBLAS_NUM_THREADS", "OMP_NUM_THREADS", "VECLIB_MAXIMUM_THREADS"):
    os.environ[_name] = "1"

WANT = {"networkx": "3.2.1", "scipy": "1.13.1", "numpy": "2.0.2"}


def check_versions():
    """Exit 2, naming the library, when one is missing or has another version."""
    for name, want in WANT.items():
        try:
            have = __import__(name).__version__
        except ImportError:
            sys.stderr.write(
                f"nx_goldens: {name} {want} is required and not installed "
                f"in {sys.executable}\n"
            )
            sys.exit(2)
        if have != want:
            sys.stderr.write(
                f"nx_goldens: {name} {want} is required, {have} is installed "
                f"in {sys.executable}\n"
            )
            sys.exit(2)


check_versions()

import networkx as nx  # noqa: E402
import numpy as np  # noqa: E402
from scipy.optimize import linear_sum_assignment, linprog  # noqa: E402


class Case:
    """One corpus entry with its networkx graphs."""

    def __init__(self, entry):
        self.params = entry["params"]
        self.raw = entry["graph"]
        self.n = self.raw["n"]
        self.source = self.raw["source"]
        self.target = self.raw["target"]
        weights = [float.fromhex(w) for w in self.raw.get("weights", [])]
        self.arcs = [(u, v, w) for (u, v), w in zip(self.raw["arcs"], weights)]
        ghosts = set(self.raw.get("ghosts", []))
        self.nodes = [v for v in range(self.n) if v not in ghosts]
        self.live = sorted({x for u, v, _ in self.arcs for x in (u, v)})

    def build(self, kind, nodes=None):
        """Return a graph of class kind over nodes (default: every declared node)."""
        g = kind()
        g.add_nodes_from(self.nodes if nodes is None else nodes)
        g.add_weighted_edges_from(self.arcs)
        return g

    def cheapest(self):
        """Return the DiGraph with parallel arcs collapsed to their minimum."""
        best = {}
        for u, v, w in self.arcs:
            best[u, v] = min(w, best.get((u, v), w))
        g = nx.DiGraph()
        g.add_nodes_from(self.nodes)
        for (u, v), w in best.items():
            g.add_edge(u, v, weight=w)
        return g

    def is_simple(self):
        """Report whether no ordered pair of nodes has two arcs."""
        return len({(u, v) for u, v, _ in self.arcs}) == len(self.arcs)

    def hexes(self, scores):
        """Return the id-indexed score vector as hexadecimal floats."""
        return [float(scores.get(v, 0.0)).hex() for v in range(self.n)]

    def dists(self, dist):
        """Return the id-indexed distance vector, None where unreachable."""
        return [float(dist[v]).hex() if v in dist else None for v in range(self.n)]

    def undirected_components(self):
        """Return the live components, each sorted, by smallest id."""
        g = self.build(nx.MultiDiGraph, self.live)
        return classes(nx.weakly_connected_components(g))


def classes(groups):
    """Return groups of ids with sorted members, sorted."""
    return sorted(sorted(int(v) for v in c) for c in groups)


def bfs(c):
    dist = nx.single_source_shortest_path_length(c.build(nx.DiGraph), c.source)
    sym = nx.single_source_shortest_path_length(c.build(nx.Graph), c.source)
    return {
        "dist": [dist.get(v) for v in range(c.n)],
        "dist_sym": [sym.get(v) for v in range(c.n)],
        "target_dist": dist.get(c.target),
    }


def sssp(c):
    dist = nx.single_source_dijkstra_path_length(c.cheapest(), c.source)
    out = c.dists(dist)
    return {"dist": out, "target_dist": out[c.target]}


def bellmanford(c):
    try:
        dist = nx.single_source_bellman_ford_path_length(c.cheapest(), c.source)
    except nx.NetworkXUnbounded:
        return {"verdict": "negcycle", "dist": None}
    return {"verdict": "ok", "dist": c.dists(dict(dist))}


def apsp(c):
    g = c.cheapest()
    if nx.negative_edge_cycle(g):
        return {"verdict": "negcycle", "matrix": None}
    dist = nx.floyd_warshall(g)
    rows = []
    for u in range(c.n):
        row = {v: d for v, d in dist[u].items() if d != math.inf} if u in dist else {u: 0.0}
        rows.append(c.dists(row))
    return {"verdict": "ok", "matrix": rows}


def yen(c):
    g = c.cheapest()
    costs = []
    try:
        for path in nx.shortest_simple_paths(g, c.source, c.target, weight="weight"):
            if len(costs) == c.params["k"]:
                break
            costs.append(float(nx.path_weight(g, path, "weight")).hex())
    except nx.NetworkXNoPath:
        pass
    return {"costs": costs}


def topo(c):
    return {"is_dag": nx.is_directed_acyclic_graph(c.build(nx.MultiDiGraph))}


def scc(c):
    g = c.build(nx.DiGraph, c.live)
    return {"components": classes(nx.strongly_connected_components(g))}


def wcc(c):
    return {"components": c.undirected_components()}


def closure(c):
    g = c.build(nx.DiGraph)
    return {
        "descendants": [
            sorted(nx.descendants(g, v)) if v in g else [] for v in range(c.n)
        ]
    }


def bcc(c):
    g = c.build(nx.MultiGraph)
    g.remove_edges_from(list(nx.selfloop_edges(g, keys=True)))
    return {
        "blocks": classes(nx.biconnected_components(g)),
        "bridges": classes(nx.bridges(g)),
        "articulation": sorted(nx.articulation_points(g)),
    }


def euler(c):
    out = {}
    for name, kind in (("directed", nx.MultiDiGraph), ("undirected", nx.MultiGraph)):
        g = c.build(kind, c.live)
        some = len(c.arcs) > 0
        out[name + "_circuit"] = some and nx.is_eulerian(g)
        out[name + "_trail"] = some and nx.has_eulerian_path(g)
    return out


def kcore(c):
    core = nx.core_number(c.build(nx.DiGraph))
    return {"coreness": [int(core.get(v, 0)) for v in range(c.n)]}


def triangles(c):
    count = nx.triangles(c.build(nx.Graph))
    per_node = [int(count.get(v, 0)) for v in range(c.n)]
    return {"per_node": per_node, "total": sum(per_node) // 3}


def diameter(c):
    if not c.live:
        return {"diameter": 0}
    g = c.build(nx.Graph)
    component = nx.node_connected_component(g, c.live[0])
    return {"diameter": int(nx.diameter(g.subgraph(component)))}


def mst(c):
    tree = nx.minimum_spanning_tree(c.build(nx.MultiGraph))
    return {
        "total": float(tree.size(weight="weight")).hex(),
        "edges": tree.number_of_edges(),
    }


def matching(c):
    g = c.build(nx.Graph)
    pairs = nx.bipartite.hopcroft_karp_matching(g, range(c.raw["nleft"]))
    return {"size": len(pairs) // 2}


def assignment(c):
    rows, cols = c.raw["rows"], c.raw["cols"]
    cost = np.array([float.fromhex(x) for x in c.raw["matrix"]]).reshape(rows, cols)
    r, k = linear_sum_assignment(cost)
    return {"total": float(math.fsum(cost[r, k])).hex()}


def betweenness_with(weight):
    def compute(c):
        out = {}
        for name, kind in (("directed", nx.DiGraph), ("undirected", nx.Graph)):
            score = nx.betweenness_centrality(
                c.build(kind), normalized=False, weight=weight
            )
            out[name] = c.hexes(score)
        return out

    return compute


def closeness(c):
    g = c.build(nx.DiGraph).reverse()
    return {"score": c.hexes(nx.closeness_centrality(g, wf_improved=True))}


def harmonic(c):
    g = c.build(nx.DiGraph).reverse()
    n = max(1, len(g) - 1)
    score = {v: s / n for v, s in nx.harmonic_centrality(g).items()}
    return {"score": c.hexes(score)}


def eigenvector(c):
    g = c.build(nx.MultiDiGraph, c.live)
    if not nx.is_strongly_connected(g):
        raise ValueError("the eigenvector corpus needs strongly connected graphs")
    return {"score": c.hexes(nx.eigenvector_centrality_numpy(g))}


def katz(c):
    alpha = float.fromhex(c.params["alpha"])
    index = {v: i for i, v in enumerate(c.live)}
    a = np.zeros((len(index), len(index)))
    for u, v, _ in c.arcs:
        a[index[v], index[u]] += 1
    x = np.linalg.solve(np.eye(len(index)) - alpha * a, np.ones(len(index)))
    x = x / np.linalg.norm(x)
    score = {v: float(x[i]) for v, i in index.items()}
    if c.is_simple():
        g = c.build(nx.DiGraph, c.live)
        reference = nx.katz_centrality_numpy(g, alpha=alpha, beta=1.0)
        if max(abs(reference[v] - score[v]) for v in score) > 1e-12:
            raise ValueError("the linear system and katz_centrality_numpy differ")
        score = reference
    return {"score": c.hexes(score)}


def pagerank(c):
    score = nx.pagerank(
        c.build(nx.MultiDiGraph, c.live),
        alpha=float.fromhex(c.params["damping"]),
        weight=None,
        tol=1e-15,
        max_iter=100000,
    )
    return {"score": c.hexes(score)}


def ppr(c):
    score = nx.pagerank(
        c.build(nx.MultiDiGraph, sorted({*c.live, c.source})),
        alpha=float.fromhex(c.params["damping"]),
        personalization={c.source: 1},
        weight=None,
        tol=1e-15,
        max_iter=100000,
    )
    return {"score": c.hexes(score)}


def maxflow(c):
    g = nx.DiGraph()
    g.add_nodes_from(range(c.n))
    for (u, v), cap in zip(c.raw["arcs"], c.raw["caps"]):
        if g.has_edge(u, v):
            g[u][v]["capacity"] += cap
        else:
            g.add_edge(u, v, capacity=cap)
    return {"value": int(nx.maximum_flow_value(g, c.source, c.target))}


def whole(x):
    """Return the integer an LP optimum stands for (the constraint matrix is
    totally unimodular, so an optimal vertex is integral)."""
    n = round(float(x))
    if abs(x - n) > 1e-6:
        raise ValueError(f"the optimum {x} is not integral")
    return n


def mincostflow(c):
    arcs, caps, costs = c.raw["arcs"], c.raw["caps"], c.raw["costs"]
    # Net outflow of every vertex but the sink; the source row is the value.
    net = np.zeros((c.n, len(arcs)))
    for k, (u, v) in enumerate(arcs):
        net[u, k] += 1
        net[v, k] -= 1
    inner = [v for v in range(c.n) if v not in (c.source, c.target)]
    bounds = [(0, cap) for cap in caps]

    def solve(objective, rows, rhs):
        r = linprog(objective, A_eq=rows, b_eq=rhs, bounds=bounds, method="highs")
        if r.status != 0:
            raise ValueError(f"linprog: {r.message}")
        return r.fun

    value = -whole(
        solve(-net[c.source], net[inner] if inner else None, np.zeros(len(inner)) if inner else None)
    )
    cost = whole(
        solve(costs, net[inner + [c.source]], np.array([0.0] * len(inner) + [value]))
    )
    if len({tuple(a) for a in arcs}) == len(arcs) and all(u != v for u, v in arcs):
        g = nx.DiGraph()
        g.add_nodes_from(range(c.n))
        for (u, v), cap, w in zip(arcs, caps, costs):
            g.add_edge(u, v, capacity=cap, weight=w)
        flow = nx.max_flow_min_cost(g, c.source, c.target)
        if nx.cost_of_flow(g, flow) != cost:
            raise ValueError("linprog and max_flow_min_cost differ")
    return {"value": value, "cost": cost}


def mincut(c):
    g = nx.Graph()
    g.add_nodes_from(c.nodes)
    for u, v, w in c.arcs:
        if u != v:
            old = g[u][v]["weight"] if g.has_edge(u, v) else 0
            g.add_edge(u, v, weight=old + int(w))
    weight, _ = nx.stoer_wagner(g)
    return {"weight": int(weight)}


def modularity(c):
    g = c.build(nx.MultiGraph, c.live)
    parts = {}
    for v in c.live:
        parts.setdefault(c.params["labels"][v], set()).add(v)
    louvain = nx.community.louvain_communities(g, weight=None, seed=1)
    return {
        "q": float(nx.community.modularity(g, list(parts.values()), weight=None)).hex(),
        "louvain_q": float(nx.community.modularity(g, louvain, weight=None)).hex(),
    }


FAMILIES = {
    "bfs": bfs,
    "sssp": sssp,
    "bellmanford": bellmanford,
    "apsp": apsp,
    "yen": yen,
    "topo": topo,
    "scc": scc,
    "wcc": wcc,
    "closure": closure,
    "bcc": bcc,
    "euler": euler,
    "kcore": kcore,
    "triangles": triangles,
    "diameter": diameter,
    "mst": mst,
    "matching": matching,
    "assignment": assignment,
    "betweenness": betweenness_with(None),
    "betweenness_weighted": betweenness_with("weight"),
    "closeness": closeness,
    "harmonic": harmonic,
    "eigenvector": eigenvector,
    "katz": katz,
    "pagerank": pagerank,
    "ppr": ppr,
    "maxflow": maxflow,
    "mincostflow": mincostflow,
    "mincut": mincut,
    "modularity": modularity,
}


def main():
    parser = argparse.ArgumentParser(description="Compute the networkx goldens.")
    parser.add_argument("--corpus", required=True, type=pathlib.Path)
    parser.add_argument("--out", required=True, type=pathlib.Path)
    args = parser.parse_args()
    script = hashlib.sha256(pathlib.Path(__file__).read_bytes()).hexdigest()
    written = 0
    for family, compute in FAMILIES.items():
        corpus = json.loads((args.corpus / f"{family}.json").read_text())
        folder = args.out / family
        folder.mkdir(parents=True, exist_ok=True)
        keep = {f"{entry['name']}.json" for entry in corpus["entries"]}
        for stale in folder.glob("*.json"):
            if stale.name not in keep:
                stale.unlink()
        for entry in corpus["entries"]:
            try:
                values = compute(Case(entry))
            except Exception as err:
                raise RuntimeError(f"{family}/{entry['name']}: {err}") from err
            golden = {
                "schema": 1,
                "family": family,
                "name": entry["name"],
                "seed": entry["seed"],
                "generator_sha256": script,
                "networkx": nx.__version__,
                "scipy": WANT["scipy"],
                "numpy": np.__version__,
                "graph": entry["graph"],
                "params": entry["params"],
                "values": values,
            }
            text = json.dumps(golden, separators=(",", ":"), allow_nan=False)
            (folder / f"{entry['name']}.json").write_text(text + "\n")
            written += 1
    print(f"{written} goldens in {len(FAMILIES)} families")


if __name__ == "__main__":
    main()
