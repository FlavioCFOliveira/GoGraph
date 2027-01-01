package wal

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// The frame of a [PagedVersion] log (storage format §14.1). Its header has a checksum of
// its own, so that the length and the position of a frame can be trusted although its
// payload is damaged, and carries a position up to which the log was durable when the
// frame was written. [Log] uses both to tell an unsynced end of the log from damage
// (tail.go).
const (
	f6Version    = 4
	f6Mask       = 6
	f6Length     = 8
	f6PrevLen    = 12
	f6Pos        = 16
	f6StoreID    = 24
	f6DurablePos = 32
	f6PayloadCRC = 40
	f6HeaderCRC  = 44
)

// ErrHeaderCRC reports a [PagedVersion] frame whose header fails its checksum.
var ErrHeaderCRC = errors.New("wal: frame header crc32c mismatch")

// frameHeader is a decoded [PagedVersion] frame header.
type frameHeader struct {
	pos, storeID, durablePos    uint64
	length, prevLen, payloadCRC uint32
	mask                        uint16 // see mask.go
}

// putPagedHeader writes the header h into dst, of [PagedHeaderSize] bytes. dst escapes:
// a caller on a hot path passes memory that is on the heap already.
func putPagedHeader(dst []byte, h *frameHeader) {
	dst = dst[:PagedHeaderSize]
	copy(dst, Magic[:])
	le := binary.LittleEndian
	le.PutUint16(dst[f6Version:], PagedVersion)
	le.PutUint16(dst[f6Mask:], h.mask)
	le.PutUint32(dst[f6Length:], h.length)
	le.PutUint32(dst[f6PrevLen:], h.prevLen)
	le.PutUint64(dst[f6Pos:], h.pos)
	le.PutUint64(dst[f6StoreID:], h.storeID)
	le.PutUint64(dst[f6DurablePos:], h.durablePos)
	le.PutUint32(dst[f6PayloadCRC:], h.payloadCRC)
	le.PutUint32(dst[f6HeaderCRC:], crc32.Update(0, castagnoli, dst[:f6HeaderCRC]))
}

// parsePagedHeader decodes and checks the header in b, of [PagedHeaderSize] bytes. An
// intact header with a version this build does not know is a format error: it is never
// the end of the log.
func parsePagedHeader(b []byte) (frameHeader, error) {
	b = b[:PagedHeaderSize]
	if [4]byte(b[:4]) != Magic {
		return frameHeader{}, ErrBadMagic
	}
	le := binary.LittleEndian
	if le.Uint32(b[f6HeaderCRC:]) != crc32.Checksum(b[:f6HeaderCRC], castagnoli) {
		return frameHeader{}, ErrHeaderCRC
	}
	if v := le.Uint16(b[f6Version:]); v != PagedVersion {
		return frameHeader{}, fmt.Errorf("%w: WAL frame of version %d, this build reads version %d", pagefile.ErrFormat, v, PagedVersion)
	}
	h := frameHeader{
		length: le.Uint32(b[f6Length:]), prevLen: le.Uint32(b[f6PrevLen:]), pos: le.Uint64(b[f6Pos:]),
		storeID: le.Uint64(b[f6StoreID:]), durablePos: le.Uint64(b[f6DurablePos:]), payloadCRC: le.Uint32(b[f6PayloadCRC:]),
		mask: le.Uint16(b[f6Mask:]),
	}
	if h.length > maxFrameSize {
		return frameHeader{}, ErrFrameTooLarge
	}
	return h, nil
}

// frameBuf is memory that [decodePagedFrame] reads one frame after another into. The payload of a
// frame read into it is valid until the next one is read. It keeps at most
// [framePayloadEagerCap] bytes.
type frameBuf struct {
	payload []byte
	head    [PagedHeaderSize]byte
}

// read reads a payload of plen bytes from r, as [readFramePayload] does, into b's memory when it is
// not longer than b may keep.
func (b *frameBuf) read(r io.Reader, plen uint32) ([]byte, error) {
	if plen == 0 || plen > framePayloadEagerCap {
		return readFramePayload(r, plen)
	}
	if n := int(plen); n > cap(b.payload) {
		b.payload = make([]byte, min(max(n, 2*cap(b.payload)), framePayloadEagerCap))
	}
	p := b.payload[:plen]
	n, err := io.ReadFull(r, p)
	return p[:n], err
}

// decodePagedFrame reads one [PagedVersion] frame. An input that ends inside the frame is
// [ErrTornFrame]. The payload lies in the memory of buf, or, when buf is nil, in memory of its own.
func decodePagedFrame(r io.Reader, buf *frameBuf) (Frame, error) {
	if buf == nil {
		buf = new(frameBuf)
	}
	head := buf.head[:]
	if _, err := io.ReadFull(r, head); err != nil {
		return Frame{}, decodeReadErr(err)
	}
	h, err := parsePagedHeader(head)
	if err != nil {
		metrics.IncCounter("store.wal.Decode.errors", 1)
		return Frame{}, err
	}
	payload, err := buf.read(r, h.length)
	if err != nil {
		return Frame{}, decodeReadErr(err)
	}
	maskPayload(payload, h.mask, 0)
	if crc32.Checksum(payload, castagnoli) != h.payloadCRC {
		metrics.IncCounter("store.wal.Decode.errors", 1)
		return Frame{}, ErrCRCMismatch
	}
	return Frame{Version: PagedVersion, Payload: payload, Pos: h.pos, PrevLen: h.prevLen, StoreID: h.storeID, DurablePos: h.durablePos}, nil
}
