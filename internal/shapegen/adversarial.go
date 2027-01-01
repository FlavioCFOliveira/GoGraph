package shapegen

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/graph/lpg"
)

// adversarial.go provides deterministic generators for "adversarial"
// property values that exercise every codec, WAL, snapshot and
// recovery path in GoGraph under the most demanding inputs: integer
// extremes (math.MaxInt64, math.MinInt64), IEEE-754 corner cases
// (NaN, ±Inf, denormals, -0), Unicode strings with NUL bytes and
// astral-plane code points (both NFC and NFD forms), bytes payloads
// of all zeros, the extremes of the storable time range, and
// strings/bytes of multi-megabyte length.
//
// The corpora are pure functions of their (empty) input — the
// returned slices are deterministic across calls and platforms —
// so goldens and property tests can pin specific entries by index.
//
// # Idempotency
//
// [ApplyAdversarialProps] is idempotent: a second call with the
// same arguments rewrites the same (key, value) pairs over
// themselves. Property-based tests pin this invariant.
//
// # NFC byte-equality
//
// The string corpus includes both NFC and NFD forms of the same
// abstract character ("é" as U+00E9 vs "e" + U+0301). The
// catalogue guarantees byte-by-byte preservation through
// SetNodeProperty/GetNodeProperty and through the persistence
// layer: callers receive back exactly the bytes they supplied,
// with no Unicode normalisation pass.
//
// # Length tiers
//
// The corpus tier covers three length scales:
//
//   - Trivial: empty string, empty []byte.
//   - Common: short ASCII, mixed-script Unicode, a handful of
//     extreme code points.
//   - Stress: a 1 MB ASCII filler string and 1 KB / 1 MB all-zero
//     byte payloads. These exist so codec/WAL tests in the same
//     sprint can validate that nothing in the persistence pipeline
//     truncates or rejects multi-megabyte values.

// AdversarialIntWeights returns the canonical int64 adversarial
// soup: signed extremes, signed extremes ± 1, ± 1, 0, ± 2^62, and
// 0 once (so the corpus is non-empty when callers index by id %
// len).
func AdversarialIntWeights() []int64 {
	return []int64{
		math.MinInt64,
		math.MinInt64 + 1,
		-(1 << 62),
		-1,
		0,
		1,
		1 << 62,
		math.MaxInt64 - 1,
		math.MaxInt64,
	}
}

// AdversarialFloatWeights returns the canonical float64
// adversarial soup, including both infinities, both signs of zero,
// the largest and smallest representable finite magnitudes, and a
// quiet NaN. Callers comparing NaN entries must use math.IsNaN
// rather than ==.
func AdversarialFloatWeights() []float64 {
	negZero := math.Copysign(0, -1)
	return []float64{
		math.Inf(-1),
		-math.MaxFloat64,
		-1.0,
		-math.SmallestNonzeroFloat64,
		negZero,
		0,
		math.SmallestNonzeroFloat64,
		1.0,
		math.MaxFloat64,
		math.Inf(+1),
		math.NaN(),
	}
}

// AdversarialStrings returns the canonical string adversarial
// soup: empty string, a short ASCII control, NUL-embedded bytes,
// all-NUL payloads, mixed-script Unicode, the NFC and NFD forms of
// "é", a BMP emoji, a triple of mathematical-bold capitals (astral
// plane code points), and a 1 MB ASCII filler string. The NFC and
// NFD entries occupy adjacent positions so callers indexing by
// (id % len) cover both forms.
func AdversarialStrings() []string {
	megaA := strings.Repeat("a", 1<<20)
	return []string{
		"",
		"ascii",
		"a\x00b",
		"\x00\x00\x00",
		"líneas con tildes ñ ü ç",
		"é",                              // NFC: U+00E9
		"é",                             // NFD: e + U+0301
		"\U0001F600",                     // 😀
		"\U0001D400\U0001D401\U0001D402", // 𝐀 𝐁 𝐂 (mathematical bold)
		megaA,
	}
}

// AdversarialBytes returns the canonical []byte adversarial soup:
// the empty slice, a 1 KB all-zero payload, a 1 MB all-zero
// payload, and a short slice of selected single-byte values
// (boundary cases for varint and length-prefixed codecs).
func AdversarialBytes() [][]byte {
	return [][]byte{
		{},
		make([]byte, 1024),
		make([]byte, 1<<20),
		{0x00, 0xFF, 0x7F, 0x80, 0x01, 0xFE},
	}
}

// AdversarialTimes returns the canonical time.Time adversarial
// soup: the earliest instant the paged storage format can hold, the Unix
// epoch, the Y2038 boundary, and the latest instant the format can hold. The
// format keeps a time as int64 UTC Unix nanoseconds
// (docs/storage-format-v1.md, value kind 5), so its extremes are
// time.Unix(0, math.MinInt64) and time.Unix(0, math.MaxInt64); the year-1 and
// year-9999 values of the retired in-memory engine are refused by the store.
func AdversarialTimes() []time.Time {
	return []time.Time{
		time.Unix(0, math.MinInt64).UTC(),
		time.Unix(0, 0).UTC(),
		time.Date(2038, 1, 19, 3, 14, 7, 0, time.UTC),
		time.Unix(0, math.MaxInt64).UTC(),
	}
}

// AdversarialBools returns both boolean values, in canonical
// (false, true) order.
func AdversarialBools() []bool {
	return []bool{false, true}
}

// Mix selects which adversarial property kinds [ApplyAdversarialProps]
// stamps on each node and edge.
type Mix struct {
	Ints, Floats, Strings, Bytes, Times, Bools bool
}

// AllMix returns a [Mix] with every kind enabled.
func AllMix() Mix {
	return Mix{Ints: true, Floats: true, Strings: true, Bytes: true, Times: true, Bools: true}
}

// Property-key constants used by [ApplyAdversarialProps] so the
// same call site rewrites the same key on every invocation,
// preserving idempotency.
const (
	AdvKeyInt    = "adv.int"
	AdvKeyFloat  = "adv.float"
	AdvKeyString = "adv.string"
	AdvKeyBytes  = "adv.bytes"
	AdvKeyTime   = "adv.time"
	AdvKeyBool   = "adv.bool"
)

// ApplyAdversarialProps decorates every node of keys, and every outgoing edge
// of those nodes in g, with a deterministic selection of adversarial
// properties chosen by mix. keys is the caller's node set in a stable order
// (for a catalogue shape, its canonical keys in interning order): the graph
// read API offers no node enumeration, so the caller supplies it. A key that
// is not a node of g receives the node properties the write API gives it.
//
// Calling this function a second time with the same (g, keys, mix) is a no-op
// (idempotent): every (key, value) pair is recomputed deterministically from
// the key's position in keys and the edge iteration index, so re-writing
// yields the same contents.
//
// Node bucket: AdversarialXxx()[idx % len(corpus)], idx the position in keys.
// Edge bucket: AdversarialXxx()[(srcIdx*7 + edgeIdx) % len(corpus)], where
// edgeIdx walks the order of [graph.View.Neighbours]. Multiplying by 7 mixes
// the source position into the edge bucket so adjacent edges of the same
// source do not all collide on the same corpus entry.
//
// The out-neighbours are read through one [graph.View] of g, released before
// any property is written. A read failure of that view is returned and no
// property is written; a nil g is a no-op returning nil.
func ApplyAdversarialProps[N comparable, W any](ctx context.Context, g *lpg.Graph[N, W], keys []N, mix Mix) error {
	if g == nil {
		return nil
	}
	out, err := outNeighbours(ctx, g, keys)
	if err != nil {
		return err
	}
	ints := AdversarialIntWeights()
	floats := AdversarialFloatWeights()
	strs := AdversarialStrings()
	bs := AdversarialBytes()
	times := AdversarialTimes()
	bools := AdversarialBools()
	for idx, key := range keys {
		applyAdversarialNode(g, key, idx, mix, ints, floats, strs, bs, times, bools)
	}
	for srcIdx, src := range keys {
		for edgeIdx, dst := range out[srcIdx] {
			applyAdversarialEdge(g, src, dst, srcIdx, edgeIdx, mix, ints, floats, strs, bs, times, bools)
		}
	}
	return nil
}

// outNeighbours returns, for each key of keys, its out-neighbours in g in
// [graph.View.Neighbours] order, read at one pinned instant.
func outNeighbours[N comparable, W any](ctx context.Context, g *lpg.Graph[N, W], keys []N) ([][]N, error) {
	v, err := g.View(ctx)
	if err != nil {
		return nil, fmt.Errorf("shapegen: open view: %w", err)
	}
	defer v.Close()
	out := make([][]N, len(keys))
	for i, k := range keys {
		for dst := range v.Neighbours(ctx, k) {
			out[i] = append(out[i], dst)
		}
		if err := v.Err(); err != nil {
			return nil, fmt.Errorf("shapegen: neighbours of %v: %w", k, err)
		}
	}
	return out, nil
}

// applyAdversarialNode stamps one node with the per-kind
// adversarial selection picked by idx. SetNodeProperty errors are
// only reachable when the underlying [adjlist.AdjList] is at
// shard capacity; in that case the caller is exercising the
// shard-full path explicitly and we drop the error here so the
// per-node loop completes without aborting the rest of the
// adversarial soup.
//
// paramTypeCombine: the (ints, floats, strs, ...) tail mirrors the AdversarialXxx() corpus order; combining types would obscure intent.
func applyAdversarialNode[N comparable, W any](
	g *lpg.Graph[N, W], key N, idx int, mix Mix,
	ints []int64, floats []float64, strs []string, bs [][]byte, times []time.Time, bools []bool,
) {
	if mix.Ints {
		_ = g.SetNodeProperty(key, AdvKeyInt, lpg.Int64Value(ints[idx%len(ints)]))
	}
	if mix.Floats {
		_ = g.SetNodeProperty(key, AdvKeyFloat, lpg.Float64Value(floats[idx%len(floats)]))
	}
	if mix.Strings {
		_ = g.SetNodeProperty(key, AdvKeyString, lpg.StringValue(strs[idx%len(strs)]))
	}
	if mix.Bytes {
		_ = g.SetNodeProperty(key, AdvKeyBytes, lpg.BytesValue(bs[idx%len(bs)]))
	}
	if mix.Times {
		_ = g.SetNodeProperty(key, AdvKeyTime, lpg.TimeValue(times[idx%len(times)]))
	}
	if mix.Bools {
		_ = g.SetNodeProperty(key, AdvKeyBool, lpg.BoolValue(bools[idx%len(bools)]))
	}
}

// applyAdversarialEdge stamps the directed edge (src, dst) with the
// per-kind adversarial selection picked by (srcIdx*7 + edgeIdx).
//
// paramTypeCombine: see [applyAdversarialNode].
func applyAdversarialEdge[N comparable, W any](
	g *lpg.Graph[N, W], src, dst N, srcIdx, edgeIdx int, mix Mix,
	ints []int64, floats []float64, strs []string, bs [][]byte, times []time.Time, bools []bool,
) {
	bucket := srcIdx*7 + edgeIdx
	if mix.Ints {
		_ = g.SetEdgeProperty(src, dst, AdvKeyInt, lpg.Int64Value(ints[bucket%len(ints)])) // no schema validator in shapegen
	}
	if mix.Floats {
		_ = g.SetEdgeProperty(src, dst, AdvKeyFloat, lpg.Float64Value(floats[bucket%len(floats)])) // no schema validator in shapegen
	}
	if mix.Strings {
		_ = g.SetEdgeProperty(src, dst, AdvKeyString, lpg.StringValue(strs[bucket%len(strs)])) // no schema validator in shapegen
	}
	if mix.Bytes {
		_ = g.SetEdgeProperty(src, dst, AdvKeyBytes, lpg.BytesValue(bs[bucket%len(bs)])) // no schema validator in shapegen
	}
	if mix.Times {
		_ = g.SetEdgeProperty(src, dst, AdvKeyTime, lpg.TimeValue(times[bucket%len(times)])) // no schema validator in shapegen
	}
	if mix.Bools {
		_ = g.SetEdgeProperty(src, dst, AdvKeyBool, lpg.BoolValue(bools[bucket%len(bools)])) // no schema validator in shapegen
	}
}
