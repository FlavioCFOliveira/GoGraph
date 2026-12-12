package migrate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/store/recovery"
	"github.com/FlavioCFOliveira/GoGraph/store/snapshot"
)

// normalize.go — the previous engine's recovery, embedded for the WAL tails
// only it can replay (user decision of 2026-12-12).
//
// Every snapshot format, legacy undirected and simple-graph stores included,
// is migrated by the streaming path (decision 543: mirror handles rebuilt by
// external sort, mirror.go; the fold, relations.go). Normalisation is kept
// for the tails that genuinely need the previous engine: a committed
// transaction above a legacy undirected or simple-graph snapshot (old edge
// semantics), in a history written before rmp #3138, or above a snapshot
// without a WAL redo position ([ErrTailNeedsOldRecovery]); and a tail that
// changes the constraint set (its final state must be validated by the bulk
// build). Such a store is first normalised: the source
// directory is copied to the scratch directory (the source is never written),
// the previous engine's recovery opens the copy — replaying the tail with the
// old semantics, migrating a legacy shape — and the recovered graph is
// captured to a fresh current-format snapshot with its final schema and an
// empty tail. The streaming path then migrates that snapshot.
//
// Memory: the previous engine holds the whole graph in RAM, as it did when
// the store was in service; this path is bounded by the old store's
// in-memory size, not by [Config.MemoryBytes].

// normalized is the outcome of a normalisation.
type normalized struct {
	gate    TailReport
	snapDir string
}

// normalize runs the previous engine's recovery over a copy of dir under
// work and captures the result to work/snapshot.
func normalize[N comparable, W any](ctx context.Context, cfg *Config[N, W], dir, work string) (*normalized, error) {
	copyDir := filepath.Join(work, "store")
	if err := copyTree(ctx, dir, copyDir); err != nil {
		return nil, err
	}
	res, err := recovery.OpenCtx[N, W](ctx, copyDir, recovery.Options[N, W]{
		Codec: cfg.Codec, WeightCodec: cfg.WeightCodec, MaxTxnOps: cfg.MaxTxnOps,
	})
	if res.Graph != nil {
		defer func() { _ = res.Graph.CloseCtx(context.WithoutCancel(ctx)) }() // a scratch graph; its vacuum goroutine is all Close releases
	}
	if err != nil {
		return nil, fmt.Errorf("migrate: previous-engine recovery: %w", err)
	}
	if !res.IsClean() {
		return nil, fmt.Errorf("%w: %w", ErrTailNotClean, res.TailErr)
	}
	snapDir := filepath.Join(work, "snapshot")
	if err := capture(res.Graph, cfg, snapDir, res.Constraints, res.Indexes); err != nil {
		return nil, err
	}
	m, err := snapshot.ReadManifestFile(filepath.Join(snapDir, "manifest.json"))
	if err != nil {
		return nil, fmt.Errorf("migrate: read the normalised manifest: %w", err)
	}
	if err := os.RemoveAll(copyDir); err != nil {
		return nil, fmt.Errorf("migrate: remove the recovered copy: %w", err)
	}
	return &normalized{
		snapDir: snapDir,
		gate: TailReport{
			Constraints: res.Constraints, Indexes: res.Indexes,
			MaxCommitTS: res.MaxCommitTS, SnapshotCommitTS: m.CommitTS,
		},
	}, nil
}

// capture writes g, as of now, to a current-format snapshot in snapDir with
// the given schema: the capture of the previous engine's checkpointer
// (store/recovery checkpointLegacy), without a WAL position.
func capture[N comparable, W any](g *lpg.Graph[N, W], cfg *Config[N, W], snapDir string, cons []recovery.ConstraintRecord, idx []recovery.IndexRecord) error {
	at := g.BeginCaptureRead()
	var cs *csr.CSR[W]
	if at != nil {
		cs = csr.BuildFromAdjListAsOf(g.AdjList(),
			func(id graph.NodeID) bool { return g.NodeExistsAsOf(id, at) },
			at.StartTS(), at.TxID())
	} else {
		cs = csr.BuildFromAdjListLive(g.AdjList(),
			func(id graph.NodeID) bool { return g.NodeExistsAsOf(id, nil) })
	}
	capt, err := snapshot.CaptureGraphWithWeightCodec[N, W](g, cs, cfg.Codec, cfg.WeightCodec, at)
	if at != nil {
		g.EndRead(at)
	}
	if err != nil {
		return fmt.Errorf("migrate: capture the recovered graph: %w", err)
	}
	if err := snapshot.WriteCapture(snapDir, capt, constraintSpecs(cons), indexSpecs(idx)); err != nil {
		return fmt.Errorf("migrate: write the normalised snapshot: %w", err)
	}
	return nil
}

// copyTree copies the regular files and directories under src to dst
// (created 0700, files 0600), skipping the WAL lock files. A symbolic link or
// any other special file in the source is refused: the source is untrusted
// input.
func copyTree(ctx context.Context, src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return fmt.Errorf("migrate: walk the source: %w", werr)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return fmt.Errorf("migrate: walk the source: %w", err)
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o700)
		case d.Type().IsRegular():
			if strings.HasSuffix(d.Name(), ".lock") {
				return nil
			}
			return copyFile(path, target)
		default:
			return fmt.Errorf("%w: %s is not a regular file or directory", ErrSourceInvalid, path)
		}
	})
}

// copyFile copies the regular file src to the new file dst (0600).
func copyFile(src, dst string) (err error) {
	in, err := os.Open(src) //nolint:gosec // G304: a regular file of the source store, reached by WalkDir without following links
	if err != nil {
		return fmt.Errorf("migrate: open %q: %w", src, err)
	}
	defer func() { err = errors.Join(err, in.Close()) }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // G304: a new file under the migration's scratch copy
	if err != nil {
		return fmt.Errorf("migrate: create %q: %w", dst, err)
	}
	defer func() {
		if cerr := out.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("migrate: close %q: %w", dst, cerr)
		}
	}()
	if _, err := io.Copy(out, in); err != nil {
		return fmt.Errorf("migrate: copy %q: %w", src, err)
	}
	return nil
}
