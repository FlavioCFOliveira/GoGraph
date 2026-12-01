package txn

// edge_props_frame.go — the OpSetEdgePropertiesByHandle WAL record (rmp #3154):
// one frame carrying every by-handle property a transaction sets, in a run, on
// one relationship.

import (
	"encoding/binary"
	"math"
)

// maxEdgePropertiesFramePayload bounds the payload of one
// [OpSetEdgePropertiesByHandle] frame. A run whose entries would exceed it is
// split across several frames, and an entry that alone exceeds it is written as
// its own [OpSetEdgePropertyByHandle] frame, so coalescing never produces a
// frame larger than the largest single-property frame would be. The per-frame
// overhead it amortises (frame header, op header, endpoints, handle) is about
// 120 bytes, under 0.2% of a full frame.
const maxEdgePropertiesFramePayload = 64 << 10

// maxEdgePropertiesFrameEntries is the largest entry count the uint16 count
// field of an [OpSetEdgePropertiesByHandle] body holds.
const maxEdgePropertiesFrameEntries = math.MaxUint16

// edgePropertiesRunLen returns the length of the run of
// [OpSetEdgePropertyByHandle] ops at the head of ops that name the same (src,
// dst, handle) as ops[0], or 0 when ops[0] is not such an op.
func edgePropertiesRunLen[N comparable, W any](ops []Op[N, W]) int {
	if len(ops) == 0 || ops[0].Kind != OpSetEdgePropertyByHandle {
		return 0
	}
	head := &ops[0]
	n := 1
	for n < len(ops) && n < maxEdgePropertiesFrameEntries {
		op := &ops[n]
		if op.Kind != OpSetEdgePropertyByHandle || op.Handle != head.Handle || op.Src != head.Src || op.Dst != head.Dst {
			break
		}
		n++
	}
	return n
}

// encodeEdgePropertiesRunV3Into writes, into buf (length 0), one v3
// [OpSetEdgePropertiesByHandle] payload for the longest prefix of the run of
// by-handle property sets at the head of ops that fits
// [maxEdgePropertiesFramePayload], and returns the payload and the number of ops
// it carries. It returns n == 0, writing nothing the caller keeps, when the run
// has fewer than two ops or its first two entries do not fit one frame: the
// caller then writes ops[0] as its own frame. Each key and value is checked
// exactly as [encodeOpEdgeProperty] checks it, so a coalesced frame refuses
// precisely what n single frames would.
func encodeEdgePropertiesRunV3Into[N comparable, W any](buf []byte, ops []Op[N, W], seq uint64, codec Codec[N], valueLimit int64) ([]byte, int, error) {
	run := edgePropertiesRunLen(ops)
	if run < 2 {
		return buf, 0, nil
	}
	buf = append(buf, OpRecordV3, byte(OpSetEdgePropertiesByHandle))
	buf = binary.LittleEndian.AppendUint64(buf, seq)
	payload, n, err := encodeEdgePropertiesByHandleInto(buf, ops[:run], codec, valueLimit)
	if err != nil || n < 2 {
		return buf, 0, err
	}
	return payload, n, nil
}

// encodeEdgePropertiesByHandleInto appends the [OpSetEdgePropertiesByHandle]
// body for the longest prefix of ops (every one an [OpSetEdgePropertyByHandle]
// on the same src, dst and handle) that keeps the payload within
// [maxEdgePropertiesFramePayload], and returns it with the entry count written.
// The first entry is always written. Layout:
//
//	codec  src
//	codec  dst
//	uint64 handle
//	uint16 count
//	count × (uint16 keyLen, [keyLen]byte key, property value)
//
// The property value is the [encodePropertyValue] encoding.
func encodeEdgePropertiesByHandleInto[N comparable, W any](buf []byte, ops []Op[N, W], codec Codec[N], valueLimit int64) ([]byte, int, error) {
	var err error
	if buf, err = codec.Encode(buf, ops[0].Src); err != nil {
		return nil, 0, err
	}
	if buf, err = codec.Encode(buf, ops[0].Dst); err != nil {
		return nil, 0, err
	}
	buf = binary.LittleEndian.AppendUint64(buf, ops[0].Handle)
	countAt := len(buf)
	buf = binary.LittleEndian.AppendUint16(buf, 0)
	n := 0
	for i := range ops {
		op := &ops[i]
		if err := checkWALSchemaString("edge property key", op.Key); err != nil {
			return nil, 0, err
		}
		if err := checkFoldablePropertyValue(op.Value, valueLimit); err != nil {
			return nil, 0, err
		}
		mark := len(buf)
		//nolint:gosec // G115: bounded by checkWALSchemaString("edge property key") just above, which fail-stops any key over maxWALSchemaStringLen (65535)
		buf = binary.LittleEndian.AppendUint16(buf, uint16(len(op.Key)))
		buf = append(buf, op.Key...)
		if buf, err = appendPropertyValue(buf, op.Value); err != nil {
			return nil, 0, err
		}
		if n > 0 && len(buf) > maxEdgePropertiesFramePayload {
			buf = buf[:mark]
			break
		}
		n++
	}
	binary.LittleEndian.PutUint16(buf[countAt:], uint16(n))
	return buf, n, nil
}
