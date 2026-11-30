// Copyright 2023 The go-fuzz-headers Authors.
// Copyright 2026 The GoGraph Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//
// Adapted from github.com/AdaLogics/go-fuzz-headers, file consumer.go, at
// commit e8a1dd7889d65b8a6f02175e0d79d7c0557db7f9 (rmp #3041).
//
// Modifications by the GoGraph Authors:
//   - Exhaustion is sticky and yields zero values instead of an error per call.
//   - Lengths and ranges are bounded by the caller ([Consumer.Intn],
//     [Consumer.String]) instead of by a package-level limit.
//   - The reflection struct filler, the tar and file generators, and every
//     package-level mutable variable were removed.

// Package fuzzconsume turns a fuzzer's byte input into a stream of typed
// primitives, so a Go fuzz target can mutate a structured program — a parameter
// tree, a sequence of protocol messages — rather than a flat byte string.
//
// It is a test-support package: only fuzz targets import it.
//
// # Exhaustion
//
// When the input runs out, every accessor returns the zero value of its type and
// [Consumer.Exhausted] reports true. Generators therefore always terminate, and a
// loop bounded by Exhausted needs no error handling. Multi-byte reads that start
// with fewer bytes left than they need are zero-padded on the right.
package fuzzconsume

import (
	"encoding/binary"
	"math"
)

// Consumer draws typed values from a fuzz input, front to back.
//
// A Consumer is not safe for concurrent use; a fuzz iteration owns exactly one.
type Consumer struct {
	data []byte
	pos  int
}

// New returns a Consumer that reads data. It retains data without copying it;
// the caller must not modify data while the Consumer is in use.
func New(data []byte) *Consumer { return &Consumer{data: data} }

// Exhausted reports whether every input byte has been consumed.
func (c *Consumer) Exhausted() bool { return c.pos >= len(c.data) }

// Remaining returns the number of input bytes not yet consumed.
func (c *Consumer) Remaining() int { return len(c.data) - c.pos }

// Byte returns the next input byte, or 0 when the input is exhausted.
func (c *Consumer) Byte() byte {
	if c.pos >= len(c.data) {
		return 0
	}
	b := c.data[c.pos]
	c.pos++
	return b
}

// Bool returns true when the next input byte is odd.
func (c *Consumer) Bool() bool { return c.Byte()&1 == 1 }

// read fills buf from the input and zero-pads what the input cannot supply.
func (c *Consumer) read(buf []byte) {
	n := copy(buf, c.data[min(c.pos, len(c.data)):])
	c.pos += n
	clear(buf[n:])
}

// Uint16 returns the next two input bytes as a big-endian uint16.
func (c *Consumer) Uint16() uint16 {
	var b [2]byte
	c.read(b[:])
	return binary.BigEndian.Uint16(b[:])
}

// Uint32 returns the next four input bytes as a big-endian uint32.
func (c *Consumer) Uint32() uint32 {
	var b [4]byte
	c.read(b[:])
	return binary.BigEndian.Uint32(b[:])
}

// Uint64 returns the next eight input bytes as a big-endian uint64.
func (c *Consumer) Uint64() uint64 {
	var b [8]byte
	c.read(b[:])
	return binary.BigEndian.Uint64(b[:])
}

// Int64 returns the next eight input bytes as a big-endian two's-complement
// int64.
func (c *Consumer) Int64() int64 {
	return int64(c.Uint64()) //nolint:gosec // G115: the two's-complement reinterpretation is the intent
}

// Float64 returns the next eight input bytes as the bits of a float64, so every
// value — NaN payloads, infinities, negative zero, subnormals — is reachable.
func (c *Consumer) Float64() float64 { return math.Float64frombits(c.Uint64()) }

// Intn returns a value in [0, n). It consumes one byte when n <= 256 and two
// otherwise, so small choices cost the fuzzer one mutation. It returns 0 for
// n <= 1 without consuming input. n must not exceed 65536.
func (c *Consumer) Intn(n int) int {
	switch {
	case n <= 1:
		return 0
	case n <= 1<<8:
		return int(c.Byte()) % n
	default:
		return int(c.Uint16()) % n
	}
}

// String returns a string of at most maxLen raw input bytes; its length is drawn
// first with [Consumer.Intn]. The bytes are not required to be valid UTF-8.
func (c *Consumer) String(maxLen int) string {
	n := min(c.Intn(maxLen+1), c.Remaining())
	if n <= 0 {
		return ""
	}
	s := string(c.data[c.pos : c.pos+n])
	c.pos += n
	return s
}
