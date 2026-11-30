package csrfile

// metrics_test.go — the csrfile counters (rmp #2532): every publish step, every
// validation class, the mapping refusal and the hint path each move exactly the
// series that names them. The metrics backend is global, so nothing here runs
// in parallel.

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/metrics"
)

type csrMetricsSink struct {
	mu   sync.Mutex
	c    map[string]uint64
	lats map[string]int
}

func (s *csrMetricsSink) IncCounter(n string, d uint64) {
	s.IncCounterLabelled(n, metrics.Labels{}, d)
}
func (s *csrMetricsSink) ObserveLatency(n string, _ time.Duration) {
	s.mu.Lock()
	s.lats[n]++
	s.mu.Unlock()
}
func (s *csrMetricsSink) SetGauge(string, float64) {}
func (s *csrMetricsSink) IncCounterLabelled(n string, ls metrics.Labels, d uint64) {
	s.mu.Lock()
	s.c[n+ls.String()] += d
	s.mu.Unlock()
}
func (s *csrMetricsSink) ObserveLatencyLabelled(string, metrics.Labels, time.Duration) {}
func (s *csrMetricsSink) SetGaugeLabelled(string, metrics.Labels, float64)             {}

// snapshot copies every counter the sink has recorded.
func (s *csrMetricsSink) snapshot() map[string]uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]uint64, len(s.c))
	for k, v := range s.c {
		out[k] = v
	}
	return out
}

func installCSRSink(t *testing.T) *csrMetricsSink {
	t.Helper()
	s := &csrMetricsSink{c: map[string]uint64{}, lats: map[string]int{}}
	metrics.SetBackend(s)
	t.Cleanup(func() { metrics.SetBackend(nil) })
	return s
}

// requireExactly fails unless the sink's counters are exactly want.
func requireExactly(t *testing.T, s *csrMetricsSink, want map[string]uint64) {
	t.Helper()
	got := s.snapshot()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %d, want %d", k, got[k], v)
		}
	}
	for k, v := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("unexpected counter %s = %d", k, v)
		}
	}
}

// faultFile wraps an *os.File, failing Truncate or Sync on demand.
type faultFile struct {
	*os.File
	failTruncate, failSync bool
}

func (f faultFile) Truncate(n int64) error {
	if f.failTruncate {
		return errInjected
	}
	return f.File.Truncate(n)
}

func (f faultFile) Sync() error {
	if f.failSync {
		return errInjected
	}
	return f.File.Sync()
}

// faultFS is the OS backend with one step made to fail. It is not osFS, so
// OpenWith over it takes the byte-backed read path.
type faultFS struct {
	step string
}

func (f faultFS) Create(path string) (File, error) {
	if f.step == "create" {
		return nil, errInjected
	}
	file, err := osFS{}.Create(path)
	if err != nil {
		return nil, err
	}
	return faultFile{File: file.(*os.File), failTruncate: f.step == "truncate", failSync: f.step == "sync"}, nil
}

func (f faultFS) Rename(o, n string) error {
	if f.step == "rename" {
		return errInjected
	}
	return os.Rename(o, n)
}
func (faultFS) Remove(p string) error             { return os.Remove(p) }
func (faultFS) ReadFile(p string) ([]byte, error) { return os.ReadFile(p) } //nolint:gosec // test path
func (f faultFS) ParentDirSync(p string) error {
	if f.step == "parent_fsync" {
		return errInjected
	}
	return parentDirFsync(p)
}

func TestMetrics_PublishFailureSteps(t *testing.T) {
	c, err := BuildFixture(FixtureSpec{Vertices: 16, Edges: 64, Seed: 3})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"create", "truncate", "sync", "rename", "parent_fsync"} {
		t.Run(step, func(t *testing.T) {
			s := installCSRSink(t)
			path := filepath.Join(t.TempDir(), "g.csr")
			if _, err := WriteToFileWith(faultFS{step: step}, path, c); !errors.Is(err, errInjected) {
				t.Fatalf("publish with a %s fault returned %v, want the injected fault", step, err)
			}
			requireExactly(t, s, map[string]uint64{
				`store.csrfile.WriteToFile.failures{step="` + step + `"}`: 1,
				"store.csrfile.WriteToFile.errors{}":                      1,
			})
			if s.lats["store.csrfile.WriteToFile"] != 1 {
				t.Errorf("WriteToFile latency samples = %d, want 1", s.lats["store.csrfile.WriteToFile"])
			}
		})
	}
	t.Run("clean", func(t *testing.T) {
		s := installCSRSink(t)
		if _, err := WriteToFile(filepath.Join(t.TempDir(), "g.csr"), c); err != nil {
			t.Fatal(err)
		}
		requireExactly(t, s, map[string]uint64{})
		if s.lats["store.csrfile.WriteToFile"] != 1 {
			t.Errorf("WriteToFile latency samples = %d, want 1", s.lats["store.csrfile.WriteToFile"])
		}
	})
}

// publishedImage writes a valid csrfile and returns its path and bytes.
func publishedImage(t *testing.T) (string, []byte) {
	t.Helper()
	c, err := BuildFixture(FixtureSpec{Vertices: 16, Edges: 64, Seed: 5})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "g.csr")
	if _, err := WriteToFile(path, c); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path) //nolint:gosec // test path
	if err != nil {
		t.Fatal(err)
	}
	return path, b
}

func TestMetrics_OpenRejectionClasses(t *testing.T) {
	cases := []struct {
		class  string
		mutate func([]byte) []byte
	}{
		{"header_too_short", func(b []byte) []byte { return b[:HeaderSize] }},
		{"bad_magic", func(b []byte) []byte { b[0] ^= 0xFF; return b }},
		{"unsupported_version", func(b []byte) []byte { binary.LittleEndian.PutUint16(b[4:6], CurrentVersion+1); return b }},
		{"unsupported_byte_order", func(b []byte) []byte { b[6] = 1; return b }},
		{"unknown_weight_kind", func(b []byte) []byte { b[24] = 0xFF; return b }},
		{"header_inconsistent", func(b []byte) []byte { return b[:len(b)-8] }},
		{"checksum", func(b []byte) []byte {
			h, _ := DecodeHeader(b)
			b[h.EdgesOffset] ^= 0x01
			return b
		}},
		{"semantic", func(b []byte) []byte {
			h, _ := DecodeHeader(b)
			binary.LittleEndian.PutUint64(b[h.EdgesOffset:], 1<<40) // edge target past every vertex
			resealCRC(b, h.TailCRCOffset)
			return b
		}},
	}
	for _, c := range cases {
		t.Run(c.class, func(t *testing.T) {
			path, img := publishedImage(t)
			if err := os.WriteFile(path, c.mutate(img), 0o600); err != nil {
				t.Fatal(err)
			}
			// The mmap path (Open) and the byte-backed path (OpenWith over a
			// non-OS backend) must both count the refusal.
			for _, open := range []func() (*Reader, error){
				func() (*Reader, error) { return Open(path) },
				func() (*Reader, error) { return OpenWith(faultFS{}, path) },
			} {
				s := installCSRSink(t)
				if r, err := open(); err == nil {
					_ = r.Close()
					t.Fatalf("a %s image was accepted", c.class)
				}
				requireExactly(t, s, map[string]uint64{
					`store.csrfile.Open.rejected{class="` + c.class + `"}`: 1,
					"store.csrfile.Open.errors{}":                          1,
				})
			}
		})
	}
}

func TestMetrics_MmapRefused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.csr")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	s := installCSRSink(t)
	if r, err := Open(path); err == nil {
		_ = r.Close()
		t.Fatal("an empty file was opened")
	}
	requireExactly(t, s, map[string]uint64{
		"store.csrfile.Open.mmap_refused{}": 1,
		"store.csrfile.Open.errors{}":       1,
	})
}

func TestMetrics_SetHint(t *testing.T) {
	path, _ := publishedImage(t)

	mapped, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	bytesBacked, err := OpenWith(faultFS{}, path)
	if err != nil {
		t.Fatal(err)
	}
	s := installCSRSink(t)
	if err := mapped.SetHint(AccessSequential); err != nil {
		t.Fatal(err)
	}
	if err := bytesBacked.SetHint(AccessRandom); err != nil {
		t.Fatal(err)
	}
	_ = mapped.Close()
	_ = bytesBacked.Close()
	if err := mapped.SetHint(AccessPattern(99)); !errors.Is(err, ErrReaderClosed) {
		t.Fatalf("SetHint after Close = %v, want ErrReaderClosed", err)
	}
	requireExactly(t, s, map[string]uint64{
		`store.csrfile.SetHint{pattern="sequential"}`: 1,
		`store.csrfile.SetHint{pattern="random"}`:     1,
		`store.csrfile.SetHint{pattern="other"}`:      1,
		"store.csrfile.SetHint.skipped{}":             1,
		"store.csrfile.SetHint.errors{}":              1,
	})
}
