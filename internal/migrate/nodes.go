package migrate

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"

	"github.com/FlavioCFOliveira/GoGraph/store/bulk"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// nodes.go — the node stream of the bulk build and the identity map.
//
// Ids are not preserved (user decision of 2026-12-12): the bulk build gives
// the nodes dense ids pagefile.FirstID, FirstID+1, … in stream order (id 0 is
// reserved, decision D550), and the stream is in ascending old NodeID order,
// so a node's paged id is FirstID plus its rank among the live old ids. The stream writes those old ids, in order, to the identity file;
// the relationship step translates an old endpoint by walking it.

// mapperKeyCodecVersion is the mapper.bin version whose keys are the store
// codec's bytes, the user-key bytes of the paged store.
const mapperKeyCodecVersion = 2

// mapperRawKeyVersion is the mapper.bin version whose keys are raw UTF-8
// strings (written before key codecs).
const mapperRawKeyVersion = 1

// nodes returns the node stream of the build. It must be read to the end
// before [pipeline.rels] runs: it writes the identity file.
func (p *pipeline[N, W]) nodes(ctx context.Context) iter.Seq2[*bulk.Node, error] {
	return func(yield func(*bulk.Node, error) bool) {
		if err := p.emitNodes(ctx, yield); err != nil {
			yield(nil, err)
		}
	}
}

// emitNodes runs the node stream; it returns the first error, or nil when the
// stream ended or the consumer stopped it.
func (p *pipeline[N, W]) emitNodes(ctx context.Context, yield func(*bulk.Node, error) bool) (err error) {
	f, err := os.CreateTemp(p.runDir, "ids-*.bin")
	if err != nil {
		return fmt.Errorf("migrate: create identity file: %w", err)
	}
	defer func() {
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("migrate: close identity file: %w", cerr)
		}
	}()
	w := bufio.NewWriterSize(f, writerBufBytes)
	c, err := p.ns.finish(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, c.close()) }()
	p.ns = nil
	var (
		nd     bulk.Node
		key    []byte
		labels []string
		props  []bulk.Property
		at     = make(map[string]int)
		idb    [8]byte
		n      uint64
	)
	for c.valid {
		if len(c.rec) < 17 {
			return fmt.Errorf("%w: node record of %d bytes", ErrScratchCorrupt, len(c.rec))
		}
		id := binary.BigEndian.Uint64(c.rec)
		key, labels, props = key[:0], labels[:0], props[:0]
		clear(at)
		hasKey, retired := false, false
		for c.valid && len(c.rec) >= 17 && binary.BigEndian.Uint64(c.rec) == id {
			r := recReader{b: c.rec[8:]}
			tag := r.u8()
			_ = r.u64() // seq: order only
			switch tag {
			case tagNodeKey:
				if hasKey {
					return fmt.Errorf("%w: mapper.bin names node %d twice", ErrSourceInvalid, id)
				}
				key, hasKey = append(key, r.rest()...), true
			case tagNodeTombstone:
				retired = true
			case tagNodeLabel:
				labels = append(labels, r.str())
			case tagNodeProp:
				k := r.str()
				v := r.value()
				if i, ok := at[k]; ok {
					props[i].Value = v // a later record of the key replaces it
				} else if r.err == nil {
					at[k] = len(props)
					props = append(props, bulk.Property{Key: k, Value: v})
				}
			default:
				return fmt.Errorf("%w: node fact tag %d", ErrScratchCorrupt, tag)
			}
			if r.err != nil {
				return r.err
			}
			n++
			if n%4096 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			c.advance()
		}
		if !hasKey || retired {
			// Facts of an id the mapper does not name, or of a tombstoned node:
			// the old restore resolved none of them to a live node.
			continue
		}
		binary.LittleEndian.PutUint64(idb[:], id)
		if _, err := w.Write(idb[:]); err != nil {
			return fmt.Errorf("migrate: write identity file: %w", err)
		}
		nd = bulk.Node{Key: key, Labels: labels, Props: props}
		if !yield(&nd, nil) {
			return nil
		}
		p.stats.Nodes++
	}
	if c.err != nil {
		return c.err
	}
	if err := w.Flush(); err != nil {
		return fmt.Errorf("migrate: write identity file: %w", err)
	}
	p.idPath = f.Name()
	return nil
}

// idMap translates old NodeIDs, queried in ascending order, to paged ids by
// walking the identity file. It is owned by one goroutine.
type idMap struct {
	f   *os.File
	r   *bufio.Reader
	err error
	cur uint64
	idx uint64
	ok  bool
}

// openIDMap opens the identity file at path, positioned on its first id.
func openIDMap(path string) (*idMap, error) {
	if path == "" {
		return nil, fmt.Errorf("%w: the node stream did not complete", ErrScratchCorrupt)
	}
	f, err := os.Open(path) //nolint:gosec // G304: the identity file this migration created under its scratch directory
	if err != nil {
		return nil, fmt.Errorf("migrate: open identity file: %w", err)
	}
	// idx is advanced before each id is read: the first id gets FirstID.
	m := &idMap{f: f, r: bufio.NewReaderSize(f, readerBufBytes), idx: pagefile.FirstID - 1}
	m.next()
	return m, m.err
}

// next reads the next old id.
func (m *idMap) next() {
	var b [8]byte
	if _, err := io.ReadFull(m.r, b[:]); err != nil {
		m.ok = false
		if !errors.Is(err, io.EOF) {
			m.err = fmt.Errorf("%w: identity file: %w", ErrScratchCorrupt, err)
		}
		return
	}
	m.cur, m.ok = binary.LittleEndian.Uint64(b[:]), true
	m.idx++
}

// lookup returns the paged id of old id old; ok is false when old is not a
// live node. Successive calls must not decrease old.
func (m *idMap) lookup(old uint64) (uint64, bool) {
	for m.ok && m.cur < old {
		m.next()
	}
	if m.ok && m.cur == old {
		return m.idx, true
	}
	return 0, false
}

// close closes the file.
func (m *idMap) close() error { return m.f.Close() }
