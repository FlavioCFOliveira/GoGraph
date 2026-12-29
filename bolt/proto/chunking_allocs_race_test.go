//go:build race

package proto

// wantMsgAllocs is the number of heap objects ReadMessage must allocate per
// single-chunk inbound message in a RACE-INSTRUMENTED build: the message buffer,
// as in a normal one. It was two until rmp #4051, when the reassembly loop used
// append(msg, make([]byte, n)...), whose temporary only a normal build elides.
const wantMsgAllocs = 1
