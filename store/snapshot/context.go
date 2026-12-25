package snapshot

import (
	"context"
	"io"

	"github.com/FlavioCFOliveira/GoGraph/internal/storefile"
)

// ctxFS is a fileSystem whose components are read only while ctx has not ended (rmp #4125).
type ctxFS struct {
	fileSystem
	ctx context.Context //nolint:containedctx // it is the context of the one migration that reads the snapshot
}

// withContext returns fsys, bound to ctx when that can end.
func withContext(ctx context.Context, fsys fileSystem) fileSystem {
	if ctx.Done() == nil {
		return fsys
	}
	return ctxFS{fileSystem: fsys, ctx: ctx}
}

// OpenComponent implements fileSystem.
func (c ctxFS) OpenComponent(path string) (ReadFile, error) {
	f, err := c.fileSystem.OpenComponent(path)
	if err != nil {
		return nil, err
	}
	r := ctxFile{ReadFile: f, r: storefile.ContextReader(c.ctx, f)}
	if s, ok := f.(io.Seeker); ok {
		return ctxSeekFile{ctxFile: r, Seeker: s}, nil
	}
	return r, nil
}

// ctxFile is a component of a ctxFS.
type ctxFile struct {
	ReadFile
	r io.Reader // of ReadFile
}

func (f ctxFile) Read(p []byte) (int, error) { return f.r.Read(p) }

// ctxSeekFile is a ctxFile that can be positioned.
type ctxSeekFile struct {
	ctxFile
	io.Seeker
}
