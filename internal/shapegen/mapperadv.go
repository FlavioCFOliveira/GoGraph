package shapegen

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/FlavioCFOliveira/GoGraph/graph"
)

// mapperadv.go provides adversarial natural-key generators that
// stress the [graph.Mapper] sharding scheme. The interesting workload
// is a flood of distinct keys that all collide on a single shard:
// it pins worst-case lock contention and validates that the FNV-1a
// shard routing introduced in commit ba813d0 holds under sustained
// pressure.
//
// # Determinism and cache
//
// [GenerateShardZeroKeys] returns the same byte-for-byte slice on
// every call for a given n, regardless of process or platform. A key
// is accepted with probability 1 / shard-count, so a sizeable corpus
// is expensive (n = 1e5 tries about 25 M candidates). The first 1e5
// keys are therefore checked into the repository, under
// testdata/shapegen/mapper_shard0_keys.txt; a longer request continues
// from the last of them, and the process keeps the result in memory.
//
// The file is a deterministic artefact of (a) the FNV-1a constants
// pinned in [graph.fnv1aString] and (b) the candidate-string format
// pinned by this file. The generator only reads it: when the first key
// no longer routes to shard 0 it computes every key again, and
//
//	go test -run TestMapperAdv_TrackedKeys ./internal/shapegen -shapegen-update
//
// rewrites the file.
//
// # Runtime shard-count discovery
//
// The function reads the active shard count via
// [graph.MapperShardCount] instead of hardcoding 256. Bumping the
// constant in graph/mapper.go automatically widens the acceptance
// filter without touching this file.

// shardZeroKeyCachePath is the on-disk cache path relative to the
// shapegen package. It is exported as a const so tests can reference
// it without fishing for the path through filepath.Join.
const shardZeroKeyCachePath = "testdata/shapegen/mapper_shard0_keys.txt"

// shardZeroKeyCache is the in-memory amortisation layer that backs
// repeated GenerateShardZeroKeys calls within the same process. The
// slice is grown monotonically on the longest n requested so far;
// every shorter request is served by reslicing the prefix.
var shardZeroKeyCache struct {
	keys []string
	mu   sync.Mutex
}

// GenerateShardZeroKeys returns n distinct strings, every one of
// which hashes to mapper shard 0 under the FNV-1a routing scheme
// pinned by [graph.Mapper]. The returned slice is deterministic
// across processes and platforms.
//
// The first call reads the tracked keys; later calls within the same
// process replay from memory in O(n). It writes no file.
//
// n must be > 0; the helper panics on n <= 0 because the catalogue
// has no use case for an empty corpus.
func GenerateShardZeroKeys(n int) []string {
	if n <= 0 {
		panic(fmt.Sprintf("shapegen: GenerateShardZeroKeys requires n > 0, got %d", n))
	}
	shardZeroKeyCache.mu.Lock()
	defer shardZeroKeyCache.mu.Unlock()

	if len(shardZeroKeyCache.keys) < n {
		shardZeroKeyCache.keys = ensureShardZeroKeys(n)
	}
	out := make([]string, n)
	copy(out, shardZeroKeyCache.keys[:n])
	return out
}

// ensureShardZeroKeys returns at least n shard-0 keys: the tracked ones
// when valid, extended when they are too few. The function is internal
// to this file and is invoked under the in-memory cache lock.
func ensureShardZeroKeys(n int) []string {
	cached, ok := loadShardZeroCache(shardZeroKeyCacheAbsPath())
	if !ok || !cacheIsValid(cached) {
		cached = nil
	}
	return extendShardZeroKeys(cached, n)
}

// shardZeroKeyCacheAbsPath resolves the package-relative cache path
// against the directory that hosts this source file. Using a
// runtime.Caller anchor keeps the resolution stable regardless of
// the cwd `go test` is invoked from.
func shardZeroKeyCacheAbsPath() string {
	_, thisFile, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(thisFile), shardZeroKeyCachePath)
}

// loadShardZeroCache reads the cache file at path and returns its
// contents one line per key. Returns (nil, false) when the file is
// absent or unreadable.
func loadShardZeroCache(path string) ([]string, bool) {
	f, err := os.Open(path) // #nosec G304 -- path is a fixed package-relative testdata file.
	if err != nil {
		return nil, false
	}
	defer func() { _ = f.Close() }()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)
	var keys []string
	for scanner.Scan() {
		keys = append(keys, scanner.Text())
	}
	if scanner.Err() != nil {
		return nil, false
	}
	return keys, true
}

// cacheIsValid verifies that the first cached key still routes to
// shard 0 under the active hash configuration, and that the last one
// names the candidate to continue from. Any drift in
// [graph.fnv1aString] or [graph.MapperShardCount] flips the bit and
// triggers full regeneration.
func cacheIsValid(keys []string) bool {
	if len(keys) == 0 {
		return false
	}
	if _, err := candidateIndex(keys[len(keys)-1]); err != nil {
		return false
	}
	m := graph.NewMapper[string]()
	id := m.Intern(keys[0])
	return graph.MapperShardOf(id) == 0
}

// candidatePrefix starts every candidate string.
const candidatePrefix = "k-"

// candidateIndex returns the i of the candidate string "k-<i>".
func candidateIndex(key string) (int, error) {
	return strconv.Atoi(strings.TrimPrefix(key, candidatePrefix))
}

// extendShardZeroKeys brute-forces strings whose FNV-1a hash modulo
// the active mapper shard count equals 0, until keys holds n. Candidate
// strings are "k-<i>" for i = 0, 1, 2, ..., continuing after the last
// of keys; the prefix is short to keep the inner loop cache-friendly
// and the suffix increments monotonically so the generated set is
// deterministic across runs.
//
// Acceptance probability is 1 / [graph.MapperShardCount], so n = 1e5
// requires roughly n * shardCount candidate evaluations. At shard
// count 256 this is ≈ 25 M evaluations; FNV-1a over 6-12 byte
// strings runs ≈ 100 Mops/s on x86_64, putting the worst-case
// generation cost at ≈ 250 ms.
func extendShardZeroKeys(keys []string, n int) []string {
	if len(keys) >= n {
		return keys
	}
	start := 0
	if len(keys) > 0 {
		last, err := candidateIndex(keys[len(keys)-1])
		if err != nil {
			panic(fmt.Sprintf("shapegen: extending keys that end with %q", keys[len(keys)-1]))
		}
		start = last + 1
	}
	keys = slices.Grow(keys, n-len(keys))
	m := graph.NewMapper[string]()
	// Pre-size the candidate buffer so the inner loop avoids
	// strconv.Itoa's allocator path on every iteration.
	buf := make([]byte, 0, 16)
	for i := start; len(keys) < n; i++ {
		buf = append(buf[:0], candidatePrefix...)
		buf = strconv.AppendInt(buf, int64(i), 10)
		s := string(buf)
		if graph.MapperShardOf(m.Intern(s)) == 0 {
			keys = append(keys, s)
		}
		// Safety lever: if the loop somehow runs away (shard count
		// changed mid-flight, hash bug, etc.) bound the cost so the
		// caller fails fast instead of hanging the suite.
		if i > 1_000*n+1_000_000 {
			panic(fmt.Sprintf(
				"shapegen: GenerateShardZeroKeys exceeded %d candidates while collecting %d keys (collected %d)",
				i, n, len(keys),
			))
		}
	}
	return keys
}
