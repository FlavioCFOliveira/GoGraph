package snapshot

// edgehandles_v4fixture_test.go — the version-4 writer, kept as a test fixture
// (rmp #3305): the production writer emits version 5, and the readers must
// still accept every file version 4 wrote.

import (
	"bufio"
	"encoding/binary"
	"hash/crc32"
	"io"
)

// writeEdgeHandlesFileV4 writes a version-4 edgehandles.bin to w: the header
// with the declared payload length, then the payload (count and the encoded
// row groups in body) as one zstd frame whose content size is that length. It
// is the writer that shipped before rmp #3305, byte for byte.
func writeEdgeHandlesFileV4(w io.Writer, count uint64, body *chunkSink) (size int64, crc uint32, err error) {
	payloadLen := int64(8 + body.n)
	bw := bufio.NewWriterSize(w, 1<<16)
	hasher := crc32.New(castagnoli)
	out := &byteCountWriter{w: io.MultiWriter(bw, hasher)}
	var hdr [16]byte
	binary.LittleEndian.PutUint32(hdr[0:4], edgeHandlesMagic)
	binary.LittleEndian.PutUint32(hdr[4:8], edgeHandlesFormatVersionPoint)
	binary.LittleEndian.PutUint64(hdr[8:16], uint64(payloadLen))
	if _, err := out.Write(hdr[:]); err != nil {
		return 0, 0, err
	}
	enc, err := getEdgeHandlesEncoder(out, payloadLen)
	if err != nil {
		return 0, 0, err
	}
	defer putEdgeHandlesEncoder(enc)
	binary.LittleEndian.PutUint64(hdr[0:8], count)
	if _, err := enc.Write(hdr[:8]); err != nil {
		return 0, 0, err
	}
	for _, c := range body.take() {
		if _, err := enc.Write(c); err != nil {
			return 0, 0, err
		}
	}
	if err := enc.Close(); err != nil {
		return 0, 0, err
	}
	if err := bw.Flush(); err != nil {
		return 0, 0, err
	}
	return out.n, hasher.Sum32(), nil
}
