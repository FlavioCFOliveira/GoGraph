//go:build !race

package proto

// wantMsgAllocs is the number of heap objects ReadMessage must allocate per
// single-chunk inbound message in a NORMAL (uninstrumented) build: exactly one,
// the reassembled message buffer the caller owns.
const wantMsgAllocs = 1
