package snapshot

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"hash"
	"hash/crc32"
	"io"

	"github.com/FlavioCFOliveira/GoGraph/graph"
	"github.com/FlavioCFOliveira/GoGraph/graph/csr"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

// This file holds the STREAMED form of the one-shot, present-time full writer
// (rmp #3303): every WriteSnapshotFull* entry point and store/bulkimport's
// publish. Those callers read the present under their own exclusion, so nothing
// requires the whole image to be held in memory before the first byte is
// written; serialising each component straight into its staging file removes
// that image (438.8 MiB on the 2012-2014 Portal BASE graph, #3301) and lets a
// cancelled context stop the write inside a component walk.
//
// The checkpointer's capture at an MVCC instant (CaptureGraph with a non-nil
// snapshot, then WriteCapture) is NOT streamed: it publishes lock-free after the
// capture, which is only sound because the image is fixed in memory first.
//
// The bytes are unchanged. Every component is produced by the same writer the
// capture runs, against the same graph state, in the same staging layout, with
// the same manifest; only the destination of the writer differs.

// cancelPollEvery is how many [cancelPoll.poll] calls pass between two reads of
// the context. A power of two, so the test is a mask; 1 024 nodes or handles of
// walk work is far below a millisecond.
const cancelPollEvery = 1 << 10

// cancelPoll checks a context from inside a component walk. A nil *cancelPoll
// never reports cancellation, which is what every caller that has no context
// (the checkpointer's capture, the exported component writers) passes.
//
// A cancelPoll is used by one goroutine at a time; it is not safe for
// concurrent use.
type cancelPoll struct {
	err  func() error // the context's Err
	done <-chan struct{}
	n    uint32
}

// newCancelPoll returns a poll of ctx, or nil when ctx can never be cancelled,
// so such a context costs the walks nothing.
func newCancelPoll(ctx context.Context) *cancelPoll {
	done := ctx.Done()
	if done == nil {
		return nil
	}
	return &cancelPoll{err: ctx.Err, done: done}
}

// poll returns ctx.Err() once the context is done, reading it once every
// [cancelPollEvery] calls.
func (p *cancelPoll) poll() error {
	if p == nil {
		return nil
	}
	p.n++
	if p.n&(cancelPollEvery-1) != 0 {
		return nil
	}
	return p.now()
}

// now returns ctx.Err() when the context is done, without blocking.
func (p *cancelPoll) now() error {
	if p == nil {
		return nil
	}
	select {
	case <-p.done:
		return p.err()
	default:
		return nil
	}
}

// pollWriter is an io.Writer that refuses every Write once its context is done.
// Component writers reach their file through a bufio.Writer, so this checks the
// context once per staging-buffer flush.
type pollWriter struct {
	w io.Writer
	p *cancelPoll
}

func (w pollWriter) Write(b []byte) (int, error) {
	if err := w.p.now(); err != nil {
		return 0, err
	}
	return w.w.Write(b)
}

// withPoll returns w checked against p, or w itself when p is nil.
func withPoll(w io.Writer, p *cancelPoll) io.Writer {
	if p == nil {
		return w
	}
	return pollWriter{w: w, p: p}
}

// rewindFile is what [writePropertiesFile] needs of a component file beyond
// [File]: positioned writes to patch the section counts, and truncate plus seek
// to restart after a registry race. *os.File satisfies it; a backend that does
// not is served by the buffered [writePropertiesSlots].
type rewindFile interface {
	io.Writer
	io.WriterAt
	io.Seeker
	Truncate(size int64) error
}

// sectionWriter counts and CRC32C-hashes the bytes written through it, so a
// writer can take the length and CRC of each section of a file separately.
type sectionWriter struct {
	w io.Writer
	h hash.Hash32
	n int64
}

func (s *sectionWriter) Write(b []byte) (int, error) {
	k, err := s.w.Write(b)
	_, _ = s.h.Write(b[:k]) // hash.Hash.Write never returns an error
	s.n += int64(k)
	return k, err
}

// take returns the length and CRC32C of the bytes written since the previous
// take, and starts a new section.
func (s *sectionWriter) take() (int64, uint32) {
	n, c := s.n, s.h.Sum32()
	s.n = 0
	s.h.Reset()
	return n, c
}

// writePropertiesFile writes properties.bin straight into f, byte-identical to
// [writePropertiesSlots], without holding the node and edge record sections in
// memory.
//
// The format writes each section's record COUNT before its records, and the
// count is known only after the walk. [writePropertiesSlots] therefore buffers
// both sections (337 MB on the 2012-2014 Portal BASE graph). This writer emits
// an 8-byte zero placeholder for each count, streams the records behind it, and
// patches both counts with WriteAt once the walk ends — before the caller's
// fsync, so the durable bytes are the final ones. The file's CRC32C is
// assembled from the CRC of each section with [crc32Combine], since the patched
// bytes were not yet known when the sections were hashed.
//
// A registry race (a property key interned during the walk) restarts the file
// from offset 0, exactly as [writePropertiesSlots] restarts its buffers. cp,
// when non-nil, is polled inside the walks and on every staging-buffer flush.
func writePropertiesFile[N comparable, W any](
	f rewindFile,
	g *lpg.Graph[N, W],
	at *lpg.Snapshot,
	snapKeys func(*lpg.PropertyKeyRegistry) []string,
	newArena func() *propValueArena,
	bufSize int,
	allEdgeSlots bool,
	cp *cancelPoll,
) (size int64, crc uint32, err error) {
	defer metrics.Time("store.snapshot.WriteProperties").Stop()
	size, crc, err = writePropertiesFileBody(f, g, at, snapKeys, newArena, bufSize, allEdgeSlots, cp)
	if err != nil {
		metrics.IncCounter("store.snapshot.WriteProperties.errors", 1)
	}
	return size, crc, err
}

// writePropertiesFileBody is [writePropertiesFile] without the metrics.
func writePropertiesFileBody[N comparable, W any](
	f rewindFile,
	g *lpg.Graph[N, W],
	at *lpg.Snapshot,
	snapKeys func(*lpg.PropertyKeyRegistry) []string,
	newArena func() *propValueArena,
	bufSize int,
	allEdgeSlots bool,
	cp *cancelPoll,
) (int64, uint32, error) {
	sec := &sectionWriter{w: withPoll(f, cp), h: crc32.New(castagnoli)}
	bw := bufio.NewWriterSize(sec, bufSize)
	// scratch is the reusable fixed-header buffer for every record (25 bytes
	// covers the larger edge header), and cnt the encoded section count.
	var scratch [25]byte
	var cnt [8]byte
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			if err := f.Truncate(0); err != nil {
				return 0, 0, err
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return 0, 0, err
			}
			bw.Reset(sec)
			sec.take()
		}
		keys := snapKeys(g.PropertyKeys())
		if err := writePropertiesPrefix(bw, keys); err != nil {
			return 0, 0, err
		}
		if len(keys) == 0 {
			// See the empty-registry short-circuit in writePropertiesSlots: an
			// empty key table proves no record exists, so both counts are zero
			// and nothing needs patching.
			metrics.IncCounter(MetricPropertiesSkippedEmptyRegistry, 1)
			if _, err := bw.Write(make([]byte, 16)); err != nil {
				return 0, 0, err
			}
			if err := bw.Flush(); err != nil {
				return 0, 0, err
			}
			n, c := sec.take()
			return n, c, nil
		}
		if err := bw.Flush(); err != nil {
			return 0, 0, err
		}
		prefixLen, prefixCRC := sec.take()

		// The node section: placeholder count, then the records.
		var zero [8]byte
		if _, err := bw.Write(zero[:]); err != nil {
			return 0, 0, err
		}
		if err := bw.Flush(); err != nil {
			return 0, 0, err
		}
		sec.take()
		arena := newArena()
		var werr error
		var nodeCount, edgeCount uint64
		cerr := streamNodePropertyRecords(g, at, keys, arena, cp, func(rec *NodePropertyEntry) error {
			if _, err := writeNodePropRecord(bw, scratch[:], rec); err != nil {
				werr = err
				return err
			}
			nodeCount++
			return nil
		})
		if werr != nil {
			return 0, 0, werr
		}
		if cerr != nil {
			if err := retryOrFail(attempt, cerr); err != nil {
				return 0, 0, err
			}
			continue
		}
		if err := bw.Flush(); err != nil {
			return 0, 0, err
		}
		nodeLen, nodeCRC := sec.take()

		// The edge section, likewise.
		if _, err := bw.Write(zero[:]); err != nil {
			return 0, 0, err
		}
		if err := bw.Flush(); err != nil {
			return 0, 0, err
		}
		sec.take()
		cerr = streamEdgePropertyRecords(g, at, keys, arena, allEdgeSlots, cp, func(rec *EdgePropertyEntry) error {
			if _, err := writeEdgePropRecord(bw, scratch[:], rec); err != nil {
				werr = err
				return err
			}
			edgeCount++
			return nil
		})
		if werr != nil {
			return 0, 0, werr
		}
		if cerr != nil {
			if err := retryOrFail(attempt, cerr); err != nil {
				return 0, 0, err
			}
			continue
		}
		if err := bw.Flush(); err != nil {
			return 0, 0, err
		}
		edgeLen, edgeCRC := sec.take()

		// Patch the two counts in place, then fold them into the CRC.
		nodeOff := prefixLen
		edgeOff := prefixLen + 8 + nodeLen
		binary.LittleEndian.PutUint64(cnt[:], nodeCount)
		if _, err := f.WriteAt(cnt[:], nodeOff); err != nil {
			return 0, 0, err
		}
		c := crc32.Update(prefixCRC, castagnoli, cnt[:])
		c = crc32Combine(c, nodeCRC, nodeLen)
		binary.LittleEndian.PutUint64(cnt[:], edgeCount)
		if _, err := f.WriteAt(cnt[:], edgeOff); err != nil {
			return 0, 0, err
		}
		c = crc32.Update(c, castagnoli, cnt[:])
		c = crc32Combine(c, edgeCRC, edgeLen)
		return edgeOff + 8 + edgeLen, c, nil
	}
}

// retryOrFail returns nil when a registry race on attempt may be retried, and
// the race error once the retry budget is spent, counting both as
// [writePropertiesSlots] does.
func retryOrFail(attempt int, cerr error) error {
	if attempt >= maxRegistryCaptureRetries {
		metrics.IncCounter("store.snapshot.WriteProperties.captureRetryExhausted", 1)
		return cerr
	}
	metrics.IncCounter("store.snapshot.WriteProperties.captureRetry", 1)
	return nil
}

// writePropertiesPrefix writes properties.bin's header and key table to w: the
// bytes [writePropertiesSlots] emits before the node count.
func writePropertiesPrefix(w io.Writer, keys []string) error {
	var b [8]byte
	binary.LittleEndian.PutUint32(b[:4], propertiesMagic)
	binary.LittleEndian.PutUint32(b[4:8], propertiesFormatVersion)
	if _, err := w.Write(b[:8]); err != nil {
		return err
	}
	binary.LittleEndian.PutUint64(b[:], uint64(len(keys)))
	if _, err := w.Write(b[:]); err != nil {
		return err
	}
	for _, key := range keys {
		if err := checkSnapshotStringLen("property key", len(key)); err != nil {
			return err
		}
		//nolint:gosec // G115: bounded by checkSnapshotStringLen("property key") just above (rmp #2743)
		binary.LittleEndian.PutUint32(b[:4], uint32(len(key)))
		if _, err := w.Write(b[:4]); err != nil {
			return err
		}
		if _, err := io.WriteString(w, key); err != nil {
			return err
		}
	}
	return nil
}

// crc32Combine returns the CRC32C of the concatenation A||B from crcA = CRC32C(A),
// crcB = CRC32C(B) and len2 = len(B), without reading either message.
//
// CRC is linear over GF(2): appending len2 bytes to A multiplies A's CRC
// register by x^(8*len2) modulo the generator, so the combined CRC is
// crcA·x^(8·len2) mod P xor crcB (the pre- and post-conditioning cancel). This
// is the method of zlib's crc32_combine (crc32.c, 1.2.12 and later: multmodp
// and x2nmodp), reimplemented here for the Castagnoli polynomial in the
// reflected bit order hash/crc32 uses; it runs in O(log len2).
func crc32Combine(crcA, crcB uint32, len2 int64) uint32 {
	if len2 <= 0 {
		return crcA
	}
	return crc32MultModP(crc32X8NModP(uint64(len2)), crcA) ^ crcB
}

// crc32CastagnoliReflected is the Castagnoli polynomial in reflected order.
const crc32CastagnoliReflected = 0x82f63b78

// crc32MultModP returns a(x)·b(x) mod P(x), both operands and the result in the
// reflected representation, where x^0 is the most significant bit.
func crc32MultModP(a, b uint32) uint32 {
	m := uint32(1) << 31
	var p uint32
	for {
		if a&m != 0 {
			p ^= b
			if a&(m-1) == 0 {
				break
			}
		}
		m >>= 1
		if b&1 != 0 {
			b = b>>1 ^ crc32CastagnoliReflected
		} else {
			b >>= 1
		}
	}
	return p
}

// crc32X8NModP returns x^(8n) mod P(x) in the reflected representation, by
// square-and-multiply over x^(2^k).
func crc32X8NModP(n uint64) uint32 {
	p := uint32(1) << 31  // x^0
	sq := uint32(1) << 30 // x^1
	// x^(8n) = (x^8)^n: start the squaring chain at x^8.
	for range 3 {
		sq = crc32MultModP(sq, sq)
	}
	for n != 0 {
		if n&1 != 0 {
			p = crc32MultModP(sq, p)
		}
		n >>= 1
		sq = crc32MultModP(sq, sq)
	}
	return p
}

// streamedCapture builds the [Capture] the one-shot present-time writer
// publishes, with every graph-derived component left as a stream: each is
// serialised into its staging file when [writeCaptureCore] reaches it, rather
// than into memory now. Only the secondary-index payloads are serialised here,
// as [captureGraph] does, because the index serializers write to a buffer.
//
// It is [captureGraph] with a nil instant, component for component: the same
// writers, the same presence rules, the same manifest inputs. The caller holds
// its exclusion across the whole publish, so reading each component at write
// time reads the same state the capture would have read. The returned Capture
// is internal to the publish and is never handed to a caller: it can be
// published once.
func streamedCapture[N comparable, W any](
	ctx context.Context,
	g *lpg.Graph[N, W],
	cs *csr.CSR[W],
	codec keyEncoder[N],
	wcodec weightEncoder[W],
) (*Capture[W], error) {
	if cs == nil {
		return nil, errors.New("snapshot: nil CSR capture")
	}
	cp := newCancelPoll(ctx)
	// Read first, as captureGraph does: the image can only be at or after it.
	out := &Capture[W]{csr: cs, wenc: wcodec, commitTS: g.MVCCStats().Now}

	out.edgeHandles = component{present: true, stream: func(f File) (int64, uint32, bool, error) {
		return writeEdgeHandles(withPoll(f, cp), g, nil, cp)
	}}
	out.labels = component{present: true, stream: func(f File) (int64, uint32, bool, error) {
		size, crc, err := writeLabels(withPoll(f, cp), g, nil, snapshotRegistry, componentBufMax, cp)
		return size, crc, true, err
	}}
	allEdgeSlots := cs.HandlesSlice() == nil
	out.properties = component{present: true, stream: func(f File) (int64, uint32, bool, error) {
		if rf, ok := f.(rewindFile); ok {
			size, crc, err := writePropertiesFile(rf, g, nil, snapshotPropertyKeys, newPropValueArena, componentBufMax, allEdgeSlots, cp)
			return size, crc, true, err
		}
		size, crc, err := writePropertiesSlots(withPoll(f, cp), g, nil, snapshotPropertyKeys, newPropValueArena, componentBufMax, allEdgeSlots, cp)
		return size, crc, true, err
	}}

	mapper := g.AdjList().Mapper()
	var writeMapper func(io.Writer) (int64, uint32, uint64, error)
	if codec != nil {
		writeMapper = func(w io.Writer) (int64, uint32, uint64, error) {
			return writeMapperN(w, mapper, codec, nil, componentBufMax)
		}
	} else if sm, ok := any(mapper).(*graph.Mapper[string]); ok {
		writeMapper = func(w io.Writer) (int64, uint32, uint64, error) {
			return writeMapperStringN(w, sm, nil, componentBufMax)
		}
	}
	if writeMapper != nil {
		out.mapper = component{present: true, stream: func(f File) (int64, uint32, bool, error) {
			size, crc, _, err := writeMapper(withPoll(f, cp))
			return size, crc, true, err
		}}
		// nodeids.bin follows mapper.bin and, as on a present-time capture,
		// reads the watermark after the mapper walk.
		out.nodeIDs = component{present: true, stream: func(f File) (int64, uint32, bool, error) {
			next := mapper.Watermark().Next()
			reserved := mapper.ReservedLimits()
			for i := range next {
				next[i] = max(next[i], reserved[i])
			}
			size, crc, err := WriteNodeIDs(withPoll(f, cp), &next)
			return size, crc, true, err
		}}
	}
	if g.TombstoneCountStored() > 0 {
		out.tombstones = component{present: true, stream: func(f File) (int64, uint32, bool, error) {
			size, crc, err := WriteTombstones(withPoll(f, cp), g, nil)
			return size, crc, true, err
		}}
	}
	var err error
	if out.indexes, err = captureIndexes(g.IndexManager()); err != nil {
		return nil, err
	}
	out.config = GraphConfig{Weightless: g.Config().Weightless}
	return out, nil
}
