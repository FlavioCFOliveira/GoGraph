package sim

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
	"github.com/FlavioCFOliveira/GoGraph/store/record"
	"github.com/FlavioCFOliveira/GoGraph/store/wal"
)

// This file runs the paged engine (graph/lpg/paged) on a [SimDisk] (sprint 382
// task 3475, gap G6): its data files through [SimPageFS] and its write-ahead
// log through [simPagedWALFS], both bound to one process incarnation, so a
// crash of the disk is a crash of the store, and the abandoned store can be
// closed without any of its I/O reaching the image the crash left.
//
// The seam is three calls: [CreatePagedStore] lays a committed, empty paged
// store on the disk; [SimDisk.PagedOptions] points a paged.Options at the
// disk; [OpenSimPaged] assembles, recovers and starts the store over it, as
// store.OpenPagedCtx does on the operating-system filesystem.

// simPagedWALFS adapts a [SimDisk] to the paged store's WAL seam
// ([paged.WALFS]). Like [SimPageFS] it belongs to the process incarnation
// current when it was built: after a crash every path operation through it
// fails with [ErrCrashedDisk], and every handle it opened is dead.
type simPagedWALFS struct {
	disk *SimDisk
	gen  uint64
}

var _ paged.WALFS = simPagedWALFS{}

func (s simPagedWALFS) OpenFile(name string, flag int) (wal.WALFile, error) {
	var h *SimFileHandle
	err := s.disk.inIncarnation(s.gen, func() (err error) {
		h, err = s.disk.OpenFile(name, flag)
		return err
	})
	if err != nil {
		return nil, err
	}
	return h, nil
}

func (s simPagedWALFS) Rename(oldPath, newPath string) error {
	return s.disk.inIncarnation(s.gen, func() error { return s.disk.Rename(oldPath, newPath) })
}

func (s simPagedWALFS) Remove(name string) error {
	return s.disk.inIncarnation(s.gen, func() error { return s.disk.Remove(name) })
}

func (s simPagedWALFS) ParentDirSync(childPath string) error {
	return s.disk.inIncarnation(s.gen, func() error { return s.disk.ParentDirSync(childPath) })
}

func (s simPagedWALFS) ReadDir(dir string) ([]string, error) {
	var names []string
	err := s.disk.inIncarnation(s.gen, func() (err error) {
		names, err = simReadDirNames(s.disk, dir)
		return err
	})
	return names, err
}

func (s simPagedWALFS) MkdirAll(dir string) error {
	return s.disk.inIncarnation(s.gen, func() error { return s.disk.MkdirAll(dir, 0) })
}

// PagedOptions returns a copy of base (the zero Options for nil) whose data
// files and WAL live on d, bound to d's current process incarnation. Take new
// options after every crash: the old ones fail every operation.
func (d *SimDisk) PagedOptions(base *paged.Options) *paged.Options {
	var o paged.Options
	if base != nil {
		o = *base
	}
	pfs := d.PageFS()
	o.FS = pfs
	o.WALFS = simPagedWALFS{disk: d, gen: pfs.gen}
	o.NoSync = false
	return &o
}

// CreatePagedStore lays a committed, empty paged store at dir on d, with the
// weight encoding weight: every byte durable and every name dir-synced, as
// the store's creation leaves them (storage format §3.2).
//
// The store is built by the production creation path, the bulk builder with an
// empty input (store.OpenPagedCtx), in a private temporary directory of the
// operating-system filesystem, and then copied onto d; the temporary directory
// is removed. The builder has no filesystem seam, and a crash during creation
// is the bulk builder's own battery: here creation is a precondition, not the
// subject. dir must not exist on d.
func CreatePagedStore(ctx context.Context, d *SimDisk, dir string, weight pagefile.WeightEncoding) error {
	if d.Exists(dir) {
		return &fs.PathError{Op: "sim: create paged store", Path: dir, Err: fs.ErrExist}
	}
	tmp, err := os.MkdirTemp("", "gograph-sim-paged-*")
	if err != nil {
		return fmt.Errorf("sim: create paged store: %w", err)
	}
	defer func() { _ = os.RemoveAll(tmp) }() // best effort: a private temporary directory
	src := filepath.Join(tmp, "store")
	in := &bulk.Input{Nodes: func(func(*bulk.Node, error) bool) {}}
	if _, err := bulk.Build(ctx, src, in, bulk.BuildOptions{
		Weight:         weight,
		MemoryBytes:    2 * bulk.MinBuildPageCacheBytes,
		PageCacheBytes: bulk.MinBuildPageCacheBytes,
	}); err != nil {
		return fmt.Errorf("sim: create paged store: %w", err)
	}
	if err := importDurable(d, src, dir); err != nil {
		return fmt.Errorf("sim: create paged store: %w", err)
	}
	return nil
}

// importDurable copies the directory tree src of the operating-system
// filesystem to dst on d: every file written and fsynced, every directory
// created and its entries dir-synced, parents first.
func importDurable(d *SimDisk, src, dst string) error {
	var dirs []string
	err := filepath.WalkDir(src, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := path.Join(dst, filepath.ToSlash(rel))
		switch {
		case e.IsDir():
			dirs = append(dirs, target)
			return d.MkdirAll(target, 0)
		case e.Type().IsRegular():
			return importFile(d, p, target)
		default:
			return fmt.Errorf("%s: not a regular file or directory", p)
		}
	})
	if err != nil {
		return err
	}
	if parent := path.Dir(dst); parent != "." && parent != "/" {
		dirs = append([]string{parent}, dirs...)
	}
	for _, dir := range dirs {
		if err := d.DirSync(dir); err != nil {
			return err
		}
	}
	return nil
}

// importFile copies the file src to dst on d and fsyncs it.
func importFile(d *SimDisk, src, dst string) error {
	in, err := os.Open(src) //nolint:gosec // G304: a file of the private temporary directory CreatePagedStore built
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }() // read-only: a close error loses nothing
	h, err := d.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY)
	if err != nil {
		return err
	}
	if _, err := io.Copy(h, in); err != nil {
		return errors.Join(err, h.Close())
	}
	if err := h.Sync(); err != nil {
		return errors.Join(err, h.Close())
	}
	return h.Close()
}

// OpenSimPaged opens the committed paged store at dir on d — recovery
// included — and returns its started graph, exactly as store.OpenPagedCtx
// opens one on the operating-system filesystem: paged.Assemble, then
// Components.Start, then paged.New. base supplies every option but the two
// filesystems, which [SimDisk.PagedOptions] binds to d's current process
// incarnation; its Weight is set from cfg (record.DetectWeightEncoding), as
// store.OpenPagedCtx sets it. On error nothing stays open.
//
// The caller closes the graph (paged.Graph.Close). After a crash of d the
// graph's every I/O fails, and Close then only stops its goroutines and
// releases its memory; the store is reopened with a new OpenSimPaged.
func OpenSimPaged[N comparable, W any](ctx context.Context, d *SimDisk, dir string, cfg paged.Config[N, W], base *paged.Options) (*paged.Graph[N, W], error) {
	o := d.PagedOptions(base)
	var enc record.WeightEncoder[W]
	if cfg.WeightCodec != nil {
		enc = cfg.WeightCodec
	}
	weight, err := record.DetectWeightEncoding[W](enc, o.WeightCopy)
	if err != nil {
		return nil, fmt.Errorf("sim: open paged store %s: weight codec: %w", dir, err)
	}
	o.Weight = &weight
	c, err := paged.Assemble(ctx, dir, o)
	if err != nil {
		return nil, fmt.Errorf("sim: open paged store %s: %w", dir, err)
	}
	closeCtx := context.WithoutCancel(ctx)
	if err := c.Start(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("sim: open paged store %s: start: %w", dir, err), c.Close(closeCtx))
	}
	g, err := paged.New[N, W](c, cfg)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("sim: open paged store %s: graph: %w", dir, err), c.Close(closeCtx))
	}
	return g, nil
}

// simLiveNode is a node visible to a new snapshot of a paged store: its user
// key (empty for a node created without one, as Cypher creates them) and its
// label names.
type simLiveNode struct {
	id     uint64
	key    string
	keyed  bool
	labels []string
}

// hasLabel reports whether the node carries label.
func (n simLiveNode) hasLabel(label string) bool { return slices.Contains(n.labels, label) }

// simLiveNodes scans the nodes visible to a new read-only transaction of g and
// returns them in id order, with their user keys and sorted label names.
func simLiveNodes(ctx context.Context, g *paged.Graph[string, float64]) (out []simLiveNode, err error) {
	tx, err := g.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("sim: scan nodes: begin: %w", err)
	}
	defer func() { err = errors.Join(err, tx.Rollback(context.WithoutCancel(ctx))) }()
	snap := tx.Snapshot()
	nc := g.Kernel().NodeCursor()
	defer nc.Close()
	nc.Scan(ctx, snap, 0, 0)
	var ids []uint32
	for nc.Next() {
		n := simLiveNode{id: nc.ID()}
		if ids, err = nc.Labels(ids[:0]); err != nil {
			return nil, fmt.Errorf("sim: scan nodes: labels of %d: %w", n.id, err)
		}
		for _, l := range ids {
			name, ok, rerr := g.Tokens().Resolve(ctx, record.TokenLabel, l)
			if rerr != nil || !ok {
				return nil, fmt.Errorf("sim: scan nodes: resolve label %d: %w (found %t)", l, rerr, ok)
			}
			n.labels = append(n.labels, name)
		}
		slices.Sort(n.labels)
		if n.key, n.keyed, err = tx.NodeKey(ctx, n.id); err != nil {
			return nil, fmt.Errorf("sim: scan nodes: key of %d: %w", n.id, err)
		}
		out = append(out, n)
	}
	if err := nc.Err(); err != nil {
		return nil, fmt.Errorf("sim: scan nodes: %w", err)
	}
	return out, nil
}

// simNodeProperty reads property prop of the node with user key key, as a new
// read-only transaction of g sees it: found is false when the node or the
// property is absent.
func simNodeProperty(ctx context.Context, g *paged.Graph[string, float64], key, prop string) (v lpg.PropertyValue, found bool, err error) {
	tx, err := g.Begin(ctx)
	if err != nil {
		return v, false, fmt.Errorf("sim: read property: begin: %w", err)
	}
	defer func() { err = errors.Join(err, tx.Rollback(context.WithoutCancel(ctx))) }()
	id, ok, err := tx.NodeID(ctx, key)
	if err != nil || !ok {
		return v, false, err
	}
	pk, ok, err := g.TokenIDs().PropertyKey(ctx, prop)
	if err != nil || !ok {
		return v, false, err
	}
	pc := g.Kernel().PropertyCursor()
	defer pc.Close()
	if ok, err := pc.InitNode(ctx, tx.Snapshot(), id); err != nil || !ok {
		return v, false, err
	}
	// Token ids are lpg ids + 1 (paged.Tokens).
	if ok, err := pc.Find(uint32(pk) + 1); err != nil || !ok {
		return v, false, err
	}
	v, err = pc.Value()
	return v, err == nil, err
}

// simNodeProps reads every property of node id, as a new read-only
// transaction of g sees it; an absent node has none.
func simNodeProps(ctx context.Context, g *paged.Graph[string, float64], id uint64) (out map[string]lpg.PropertyValue, err error) {
	tx, err := g.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("sim: read properties: begin: %w", err)
	}
	defer func() { err = errors.Join(err, tx.Rollback(context.WithoutCancel(ctx))) }()
	pc := g.Kernel().PropertyCursor()
	defer pc.Close()
	if ok, err := pc.InitNode(ctx, tx.Snapshot(), id); err != nil || !ok {
		return nil, err
	}
	out = map[string]lpg.PropertyValue{}
	for pc.Next() {
		v, err := pc.Value()
		if err != nil {
			return nil, err
		}
		name, ok, err := g.Tokens().Resolve(ctx, record.TokenPropKey, pc.Key())
		if err != nil || !ok {
			return nil, fmt.Errorf("sim: resolve property key %d: %w (found %t)", pc.Key(), err, ok)
		}
		out[name] = v
	}
	return out, pc.Err()
}

// simWalkLiveNodes calls fn with the id and user key of every live node of g,
// in id order, until fn returns false. A graph backed by the paged engine is
// read from the store (a new read-only transaction of [simLiveNodes]; unkeyed
// nodes are skipped); an in-memory graph is walked through its key mapper,
// skipping tombstoned ids. It is how a substrate oracle enumerates the nodes
// the engine holds without going through Cypher.
func simWalkLiveNodes(g *lpg.Graph[string, float64], fn func(id graph.NodeID, key string) bool) error {
	if pg, ok := g.Backend().(*paged.Graph[string, float64]); ok && pg != nil {
		nodes, err := simLiveNodes(context.Background(), pg)
		if err != nil {
			return err
		}
		for _, n := range nodes {
			if n.keyed && !fn(graph.NodeID(n.id), n.key) {
				return nil
			}
		}
		return nil
	}
	type entry struct {
		key string
		id  graph.NodeID
	}
	var entries []entry
	// Collected first and tested after the walk: the walk must not re-enter
	// the mapper (graph.Mapper.Walk).
	g.AdjList().Mapper().Walk(func(id graph.NodeID, key string) bool {
		entries = append(entries, entry{key: key, id: id})
		return true
	})
	for _, e := range entries {
		if g.IsTombstonedStored(e.id) {
			continue
		}
		if !fn(e.id, e.key) {
			return nil
		}
	}
	return nil
}
