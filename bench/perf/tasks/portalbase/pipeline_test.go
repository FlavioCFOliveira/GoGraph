package portalbase

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/fixture"
	"github.com/FlavioCFOliveira/GoGraph/graph/lpg/paged"
	"github.com/FlavioCFOliveira/GoGraph/store"
	"go.uber.org/goleak"
)

// decoderCounts are the PropDecoders values the identity tests compare with
// the sequential load (0): one worker, the default, and more workers than the
// sample has units.
var decoderCounts = []int{1, DefaultDecoders, MaxDecoders}

// TestDecodersDoNotChangeTheLoad: the pipelined load emits exactly what the
// sequential load emits (records, counts, fidelity, digest), and the bulk
// store it publishes is byte-identical.
func TestDecodersDoNotChangeTheLoad(t *testing.T) {
	t.Parallel()
	truth := synthetic(t)
	ctx := context.Background()
	want, err := load(ctx, truth.Dataset, discardSink{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	wantDir := filepath.Join(t.TempDir(), "store")
	wantBulk, err := ingestBulk(ctx, truth.Dataset, wantDir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if wantBulk.Digest != want.Digest {
		t.Fatalf("sequential bulk digest %x, parse digest %x", wantBulk.Digest, want.Digest)
	}
	for _, d := range decoderCounts {
		got, err := load(ctx, truth.Dataset, discardSink{}, d)
		if err != nil {
			t.Fatalf("decoders=%d: %v", d, err)
		}
		if got.Digest != want.Digest || got.Records != want.Records ||
			checkVolumes("pipelined", got.Volumes, want.Volumes) != nil || !mapsEqual(got.Fidelity, want.Fidelity) {
			t.Errorf("decoders=%d: digest %x records %d, sequential %x %d", d, got.Digest, got.Records, want.Digest, want.Records)
		}
		dir := filepath.Join(t.TempDir(), "store")
		bulk, err := ingestBulk(ctx, truth.Dataset, dir, d)
		if err != nil {
			t.Fatalf("decoders=%d: bulk: %v", d, err)
		}
		if bulk.Digest != want.Digest {
			t.Errorf("decoders=%d: bulk digest %x, sequential %x", d, bulk.Digest, want.Digest)
		}
		requireSameFiles(t, wantDir, dir)
	}
}

func mapsEqual(a, b map[string]int64) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// requireSameFiles requires the paged stores at a and b to hold the same
// logical content (fixture.Logical: nodes, labels, properties, relationships)
// and the same set of data files (pages/). Their bytes differ by construction: every
// paged store carries its own random store id (pagefile.CreateOptions.StoreID).
func requireSameFiles(t *testing.T, a, b string) {
	t.Helper()
	ctx := context.Background()
	logical := func(dir string) (uint64, []string) {
		var names []string
		if err := filepath.WalkDir(dir, func(p string, e os.DirEntry, err error) error {
			if err != nil || !e.Type().IsRegular() {
				return err
			}
			rel, err := filepath.Rel(dir, p)
			if strings.HasPrefix(filepath.ToSlash(rel), "pages/") {
				// The data files; the WAL's segment count follows the
				// builder's log volume, which is not byte-reproducible.
				names = append(names, rel)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		o, err := store.OpenPagedCtx(ctx, dir, fixture.StoreOptions(nil), &paged.Options{NoSync: true})
		if err != nil {
			t.Fatal(err)
		}
		fp, err := fixture.Logical(o.Graph())
		if err := errors.Join(err, o.Close()); err != nil {
			t.Fatal(err)
		}
		return fp, names
	}
	// Names first: opening a store writes into it (recovery, final checkpoint).
	fa, na := logical(a)
	fb, nb := logical(b)
	if len(na) == 0 {
		t.Fatalf("%s holds no file", a)
	}
	if !slices.Equal(na, nb) {
		t.Errorf("data files differ: sequential %v, pipelined %v", na, nb)
	}
	if fa != fb {
		t.Errorf("logical content differs: sequential %016x, pipelined %016x", fa, fb)
	}
}

// withoutCreatedAt returns the JSON body of a snapshot manifest without its
// creation time, the one field two publications of one graph differ in (the
// checksum trailer after the body covers it, so it is dropped too).
func withoutCreatedAt(t *testing.T, b []byte) []byte {
	t.Helper()
	var m map[string]any
	if err := json.NewDecoder(bytes.NewReader(b)).Decode(&m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["created_at"]; !ok {
		t.Fatal("manifest without created_at")
	}
	delete(m, "created_at")
	out, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// failingSink fails the write number at and cancels cancel (when set) at the
// write number at instead; it otherwise discards.
type failingSink struct {
	n      int
	at     int
	cancel context.CancelFunc
}

var errInjected = errors.New("injected write failure")

func (s *failingSink) step() error {
	s.n++
	if s.n != s.at {
		return nil
	}
	if s.cancel != nil {
		s.cancel()
		return nil
	}
	return errInjected
}

func (s *failingSink) node(string, string, []prop) error         { return s.step() }
func (s *failingSink) setProps(string, []prop) error             { return s.step() }
func (s *failingSink) edge(string, string, string, []prop) error { return s.step() }

// TestPipelineErrorsAreSequential: with several faults in the input, the
// pipelined load returns the error the sequential load returns (the first in
// reading order), although later units fail first in the workers; a write
// error is attributed to the same write.
func TestPipelineErrorsAreSequential(t *testing.T) {
	t.Parallel()
	truth := synthetic(t)
	ctx := context.Background()
	y := truth.Dataset.Years[0]
	broken := truth.Dataset
	// The registry (last unit) and the first announcements xlsx (an early
	// unit, read while the contracts are normalised) both contradict their
	// expected row counts.
	broken.Rows = map[string]int64{registryJSONName: 1, announcementsXLSX(y): 1}
	for _, c := range []struct {
		name string
		ds   Dataset
		sink func() sink
		is   error
	}{
		{"source", broken, func() sink { return discardSink{} }, ErrSource},
		{"source-writer", broken, func() sink { return &failingSink{} }, ErrSource},
		{"write", truth.Dataset, func() sink { return &failingSink{at: 5000} }, errInjected},
		{"write-last", truth.Dataset, func() sink {
			return &failingSink{at: int(goldenSyntheticNodes + goldenSyntheticRels)}
		}, errInjected},
	} {
		_, want := load(ctx, c.ds, c.sink(), 0)
		if !errors.Is(want, c.is) {
			t.Fatalf("%s: sequential error %v, want %v", c.name, want, c.is)
		}
		for _, d := range decoderCounts {
			_, got := load(ctx, c.ds, c.sink(), d)
			if !errors.Is(got, c.is) || got.Error() != want.Error() {
				t.Errorf("%s decoders=%d:\n got %v\nwant %v", c.name, d, got, want)
			}
		}
	}
}

// TestPipelineCancellation: a load cancelled before it starts or part-way
// returns the context's error, and every decode worker and the writer have
// ended when load returns. Not parallel, so the leak check sees only this
// test's goroutines.
func TestPipelineCancellation(t *testing.T) {
	defer goleak.VerifyNone(t, goleak.IgnoreCurrent())
	truth := synthetic(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := load(ctx, truth.Dataset, &failingSink{}, DefaultDecoders); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled: %v", err)
	}
	// Part-way: the writer cancels at a write, during the contracts and while
	// the workers are decoding ahead. (The sequential load polls the context
	// every 4096 records only, so it is not compared here.)
	for _, at := range []int{100, 5000} {
		for _, d := range decoderCounts {
			ctx, cancel := context.WithCancel(context.Background())
			_, err := load(ctx, truth.Dataset, &failingSink{at: at, cancel: cancel}, d)
			cancel()
			if !errors.Is(err, context.Canceled) {
				t.Errorf("cancelled at write %d, decoders=%d: %v", at, d, err)
			}
		}
	}
}

// TestCheckDecoders: PropDecoders accepts 0–MaxDecoders only.
func TestCheckDecoders(t *testing.T) {
	t.Parallel()
	for s, ok := range map[string]bool{"0": true, "4": true, "64": true, "-1": false, "65": false, "x": false, "": false} {
		if err := checkDecoders(s); (err == nil) != ok {
			t.Errorf("checkDecoders(%q) = %v", s, err)
		}
	}
}
