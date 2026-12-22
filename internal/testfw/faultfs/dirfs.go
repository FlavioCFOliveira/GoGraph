package faultfs

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// PageFS forwards the optional directory surface of the data-file seam, so
// the paged bulk builder (store/bulk) and the index build's spill
// (graph/lpg/paged) run through the wrapper. Its backend must implement
// pagefile.DirFS too; otherwise both methods fail with an error naming it.
var _ pagefile.DirFS = (*PageFS)(nil)

// ReadDir lists dir through the backend ([KindReadDir]), in a seeded random
// order under [Config.ShuffleReadDir] (which breaks the sorted order the
// pagefile.DirFS contract promises, as Lucene ShuffleFS breaks listing
// order: use it to prove a caller does not depend on it).
func (p *PageFS) ReadDir(dir string) ([]string, error) {
	inner, err := p.dirFS("readdir", dir)
	if err != nil {
		return nil, err
	}
	d := p.begin(&req{kind: KindReadDir, path: dir, off: -1})
	defer p.leave(&d)
	if d.err != nil {
		return nil, d.err
	}
	names, err := inner.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	p.shuffle(names)
	return names, nil
}

// RemoveAll removes path and everything under it through the backend
// ([KindRemove], path path); the disk usage of every file under it is
// released.
func (p *PageFS) RemoveAll(path string) error {
	inner, err := p.dirFS("removeall", path)
	if err != nil {
		return err
	}
	d := p.begin(&req{kind: KindRemove, path: path, off: -1})
	defer p.leave(&d)
	if d.err != nil {
		return d.err
	}
	if err := inner.RemoveAll(path); err != nil {
		return err
	}
	p.removedTree(path)
	return nil
}

// dirFS returns the backend's directory surface.
func (p *PageFS) dirFS(op, path string) (pagefile.DirFS, error) {
	d, ok := p.inner.(pagefile.DirFS)
	if !ok {
		return nil, fmt.Errorf("faultfs: %s %s: backend %T does not implement pagefile.DirFS", op, path, p.inner)
	}
	return d, nil
}

// removedTree releases the usage of path and of every file under it.
func (c *Controller) removedTree(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prefix := path + string(filepath.Separator)
	for _, p := range sortedKeys(c.sizes) {
		if p == path || strings.HasPrefix(p, prefix) {
			c.setSizeLocked(p, 0)
			delete(c.sizes, p)
		}
	}
	for p := range c.sealed {
		if p == path || strings.HasPrefix(p, prefix) {
			delete(c.sealed, p)
		}
	}
}
