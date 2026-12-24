package pagerecord_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/stress"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

// sizeFile is a pagefile.File that tracks only its size: the allocator
// extends and stats data files, it never reads or writes their pages.
type sizeFile struct {
	mu   sync.Mutex
	size int64 // guarded by mu
}

func (f *sizeFile) ReadAt(p []byte, off int64) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if off >= f.size {
		return 0, io.EOF
	}
	clear(p)
	return len(p), nil
}

func (f *sizeFile) WriteAt(p []byte, _ int64) (int, error) { return len(p), nil }
func (f *sizeFile) Sync() error                            { return nil }
func (f *sizeFile) Close() error                           { return nil }

func (f *sizeFile) Truncate(size int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.size = size
	return nil
}

func (f *sizeFile) Stat() (fs.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return sizeInfo(f.size), nil
}

// sizeInfo is the fs.FileInfo of a sizeFile.
type sizeInfo int64

func (s sizeInfo) Name() string       { return "data" }
func (s sizeInfo) Size() int64        { return int64(s) }
func (s sizeInfo) Mode() fs.FileMode  { return 0o600 }
func (s sizeInfo) ModTime() time.Time { return time.Time{} }
func (s sizeInfo) IsDir() bool        { return false }
func (s sizeInfo) Sys() any           { return nil }

// spaceModel is the space map of one file kept by the test: the SPACE_MAP
// page images the allocator reads, and the pages the model holds live.
type spaceModel struct {
	k    pagefile.FileKind
	mu   sync.Mutex
	maps map[uint64]*[pagefile.PageSize / 8]uint64 // guarded by mu
	live map[uint64]bool                           // guarded by mu
}

func (m *spaceModel) ReadPage(_ context.Context, k pagefile.FileKind, pageNo uint64, dst *[pagefile.PageSize / 8]uint64) error {
	if k != m.k {
		return fmt.Errorf("ReadPage of %s from the allocator of %s", k, m.k)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if img := m.maps[pageNo]; img != nil {
		*dst = *img
	} else {
		clear(dst[:])
	}
	return nil
}

var errApplyRefused = errors.New("pagerecord: apply refused by the test")

// alloc returns the apply function of an allocation: it checks the
// Allocation against §6 and the model, then marks the page ALLOCATED, unless
// refuse is set.
func (m *spaceModel) alloc(refuse bool, got *uint64) func(pagefile.Allocation) error {
	return func(a pagefile.Allocation) error {
		m.mu.Lock()
		defer m.mu.Unlock()
		g, mp, pig, ok := pagefile.SpaceMapLocate(m.k, a.Page)
		switch {
		case a.Kind != m.k || !ok || g != a.Group || mp != a.MapPage || pig != a.PageInGroup:
			return fmt.Errorf("allocation %+v does not match SpaceMapLocate (%d, %d, %d, %v)", a, g, mp, pig, ok)
		case pagefile.IsReservedPage(m.k, a.Page):
			return fmt.Errorf("allocation of the reserved page %d of %s (§5.3)", a.Page, m.k)
		case m.live[a.Page]:
			return fmt.Errorf("page %d of %s handed out while live", a.Page, m.k)
		}
		img := m.maps[mp]
		if img == nil {
			return fmt.Errorf("page %d of %s allocated in group %d, which has no space map", a.Page, m.k, g)
		}
		word, shift, ok := pagefile.SpaceMapField(pig)
		if !ok {
			return fmt.Errorf("SpaceMapField(%d) not ok", pig)
		}
		if c := pagefile.SpaceCodeAt(img[word], shift); c != pagefile.SpaceFree {
			return fmt.Errorf("page %d of %s allocated with space code %v, want FREE", a.Page, m.k, c)
		}
		if refuse {
			return errApplyRefused
		}
		img[word] = pagefile.WithSpaceCode(img[word], shift, pagefile.SpaceAllocated)
		m.live[a.Page] = true
		*got = a.Page
		return nil
	}
}

// initGroup writes the map page of group g, unless it is there.
func (m *spaceModel) initGroup(g uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mp := pagefile.SpaceMapPageOf(g)
	if m.maps[mp] == nil {
		m.maps[mp] = new([pagefile.PageSize / 8]uint64)
		hw := pagefile.SpaceMapHeader(g).Words()
		copy(m.maps[mp][:4], hw[:])
	}
}

// free returns the apply function of a free.
func (m *spaceModel) free(a pagefile.Allocation) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	img := m.maps[a.MapPage]
	word, shift, ok := pagefile.SpaceMapField(a.PageInGroup)
	if img == nil || !ok || pagefile.SpaceCodeAt(img[word], shift) != pagefile.SpaceAllocated || !m.live[a.Page] {
		return fmt.Errorf("free of page %d of %s that is not ALLOCATED and live", a.Page, m.k)
	}
	img[word] = pagefile.WithSpaceCode(img[word], shift, pagefile.SpaceFree)
	delete(m.live, a.Page)
	return nil
}

// TestAllocatorModel drives random allocate/free sequences, serially and
// from concurrent goroutines, against the space-map model.
func TestAllocatorModel(t *testing.T) {
	testfw.Begin(t)
	for _, k := range []pagefile.FileKind{pagefile.FileKindProps, pagefile.FileKindDense, pagefile.FileKindIndex, pagefile.FileKindUndo} {
		t.Run(k.String(), func(t *testing.T) {
			env := testfw.Begin(t)
			r := env.Rand()
			m := &spaceModel{k: k, maps: map[uint64]*[pagefile.PageSize / 8]uint64{}, live: map[uint64]bool{}}
			m.initGroup(0) // as creation does
			a, err := pagefile.NewAllocator(pagefile.AllocatorConfig{Kind: k, File: &sizeFile{}, Pages: m, MaxPending: testfw.IntBetween(r, 1, 16),
				InitGroup: func(_ context.Context, g uint64) error { m.initGroup(g); return nil }})
			if err != nil {
				t.Fatalf("NewAllocator(%s): %v", k, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			var mine []uint64
			extent := a.Extent()
			step := func(refuse bool) error {
				var got uint64
				page, err := a.Alloc(ctx, r.Uint32(), m.alloc(refuse, &got))
				switch {
				case refuse && !errors.Is(err, errApplyRefused):
					return fmt.Errorf("Alloc with a refusing apply: page %d err %w, want the apply's error", page, err)
				case refuse:
					return nil
				case err != nil:
					return fmt.Errorf("Alloc: %w", err)
				case page != got || page >= a.Extent():
					return fmt.Errorf("Alloc returned page %d (applied %d, extent %d)", page, got, a.Extent())
				}
				mine = append(mine, page)
				return nil
			}
			for range testfw.AtLeast(r, 400) {
				if len(mine) > 0 && r.IntN(3) == 0 {
					i := r.IntN(len(mine))
					if err := a.Free(mine[i], m.free); err != nil {
						t.Fatalf("Free(%d): %v", mine[i], err)
					}
					mine = slices.Delete(mine, i, i+1)
				} else if err := step(r.IntN(20) == 0); err != nil {
					t.Fatal(err)
				}
				if e := a.Extent(); e < extent {
					t.Fatalf("Extent fell from %d to %d", extent, e)
				} else {
					extent = e
				}
			}
			if err := a.Free(1, m.free); !errors.Is(err, pagefile.ErrNotAllocatable) {
				t.Fatalf("Free of the meta page: %v, want pagefile.ErrNotAllocatable", err)
			}
			if err := a.Free(a.Extent(), m.free); !errors.Is(err, pagefile.ErrNotAllocatable) {
				t.Fatalf("Free of a page at the extent: %v, want pagefile.ErrNotAllocatable", err)
			}
			worker := func(ctx context.Context, g *stress.Goroutine) error {
				var own []uint64
				for range g.Ops {
					if g.Stopped() {
						return nil
					}
					if len(own) > 0 && g.Rand.IntN(3) == 0 {
						i := g.Rand.IntN(len(own))
						if err := a.Free(own[i], m.free); err != nil {
							return fmt.Errorf("Free(%d): %w", own[i], err)
						}
						own = slices.Delete(own, i, i+1)
						continue
					}
					var got uint64
					page, err := a.Alloc(ctx, g.Rand.Uint32(), m.alloc(false, &got))
					if err != nil || page != got {
						return fmt.Errorf("Alloc: page %d applied %d err %w", page, got, err)
					}
					own = append(own, page)
				}
				return nil
			}
			stress.Run(t, env, stress.Config{Workers: []stress.Worker{worker}, Ops: testfw.AtLeast(r, 400), Levels: stress.Levels(env)})
			m.mu.Lock()
			n := len(m.live)
			m.mu.Unlock()
			if n < len(mine) {
				t.Fatalf("model holds %d live pages, fewer than the serial phase's %d", n, len(mine))
			}
		})
	}
}

// idModel is the IDLog of TestIDAllocatorModel: the durable high-water and
// free-id bits, plus the ids the test holds live.
type idModel struct {
	mu        sync.Mutex
	hw        uint64          // guarded by mu
	free      map[uint64]bool // guarded by mu
	live      map[uint64]bool // guarded by mu
	violation string          // guarded by mu
}

func (m *idModel) fail(format string, args ...any) {
	if m.violation == "" {
		m.violation = fmt.Sprintf(format, args...)
	}
}

func (m *idModel) RaiseHighWater(_ context.Context, _ pagefile.IDKind, hw uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hw = max(m.hw, hw)
	return nil
}

func (m *idModel) TakeFree(_ context.Context, _ pagefile.IDKind, fromEntry uint64, maxIDs int, dst []uint64) ([]uint64, uint64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	ids := slices.Sorted(maps.Keys(m.free))
	i, _ := slices.BinarySearch(ids, fromEntry<<6)
	if i == len(ids) {
		return dst, 0, false, nil
	}
	entry := ids[i] >> 6
	n := 0
	for ; i < len(ids) && ids[i]>>6 == entry && n < maxIDs; i++ {
		dst = append(dst, ids[i])
		delete(m.free, ids[i])
		n++
	}
	next := entry + 1
	if i < len(ids) && ids[i]>>6 == entry {
		next = entry
	}
	return dst, next, true, nil
}

func (m *idModel) ReturnFree(_ context.Context, _ pagefile.IDKind, ids []uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !slices.IsSorted(ids) {
		m.fail("ReturnFree ids not ascending: %v", ids)
	}
	for _, id := range ids {
		switch {
		case id == 0:
			m.fail("ReturnFree of the reserved id 0")
		case m.live[id]:
			m.fail("ReturnFree of live id %d: it would be handed out twice", id)
		case m.free[id]:
			m.fail("ReturnFree of id %d, already free", id)
		}
		m.free[id] = true
	}
	return nil
}

// handOut records an id the allocator returned and checks it.
func (m *idModel) handOut(a *pagefile.IDAllocator, id uint64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case id < pagefile.FirstID || id > a.Kind().MaxID():
		return fmt.Errorf("id %d outside [%d, %d]", id, pagefile.FirstID, a.Kind().MaxID())
	case m.live[id]:
		return fmt.Errorf("id %d handed out twice", id)
	case id >= m.hw:
		return fmt.Errorf("id %d handed out before a high-water above it was logged (durable %d)", id, m.hw)
	case id >= a.HighWater():
		return fmt.Errorf("id %d at or above the in-RAM high-water %d", id, a.HighWater())
	}
	m.live[id] = true
	return nil
}

// release frees a live id as purge does.
func (m *idModel) release(a *pagefile.IDAllocator, id uint64) {
	m.mu.Lock()
	delete(m.live, id)
	m.free[id] = true
	m.mu.Unlock()
	a.Release(id)
}

// TestIDAllocatorModel drives an IDAllocator of each kind serially and from
// concurrent goroutines and checks the never-duplicate invariant (§5.4).
func TestIDAllocatorModel(t *testing.T) {
	testfw.Begin(t)
	for _, kind := range []pagefile.IDKind{pagefile.IDNode, pagefile.IDRel} {
		t.Run(kind.String(), func(t *testing.T) {
			env := testfw.Begin(t)
			r := env.Rand()
			m := &idModel{free: map[uint64]bool{}, live: map[uint64]bool{}}
			streams := testfw.IntBetween(r, 1, 8)
			a, err := pagefile.NewIDAllocator(pagefile.IDAllocatorConfig{Kind: kind, Log: m, Streams: streams, CacheIDs: testfw.IntBetween(r, 0, pagefile.FreeIDBits)})
			if err != nil {
				t.Fatalf("NewIDAllocator: %v", err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			var mine []uint64
			hw := a.HighWater()
			for range testfw.AtLeast(r, 1000) {
				if len(mine) > 0 && r.IntN(3) == 0 {
					i := r.IntN(len(mine))
					m.release(a, mine[i])
					mine = slices.Delete(mine, i, i+1)
					continue
				}
				id, err := a.Allocate(ctx, r.IntN(streams))
				if err != nil {
					t.Fatalf("Allocate: %v", err)
				}
				if err := m.handOut(a, id); err != nil {
					t.Fatal(err)
				}
				mine = append(mine, id)
				if h := a.HighWater(); h < hw {
					t.Fatalf("HighWater fell from %d to %d", hw, h)
				} else {
					hw = h
				}
			}
			if _, err := a.Allocate(ctx, streams); !errors.Is(err, pagefile.ErrInvalidStream) {
				t.Fatalf("Allocate on stream %d of %d: %v, want pagefile.ErrInvalidStream", streams, streams, err)
			}
			worker := func(ctx context.Context, g *stress.Goroutine) error {
				var own []uint64
				for range g.Ops {
					if g.Stopped() {
						return nil
					}
					if len(own) > 0 && g.Rand.IntN(3) == 0 {
						i := g.Rand.IntN(len(own))
						m.release(a, own[i])
						own = slices.Delete(own, i, i+1)
						continue
					}
					id, err := a.Allocate(ctx, g.Index%streams)
					if err != nil {
						return fmt.Errorf("Allocate: %w", err)
					}
					if err := m.handOut(a, id); err != nil {
						return err
					}
					own = append(own, id)
				}
				return nil
			}
			stress.Run(t, env, stress.Config{Workers: []stress.Worker{worker}, Ops: testfw.AtLeast(r, 1000), Levels: stress.Levels(env)})
			if err := a.Close(ctx); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if _, err := a.Allocate(ctx, 0); !errors.Is(err, pagefile.ErrIDAllocatorClosed) {
				t.Fatalf("Allocate after Close: %v, want pagefile.ErrIDAllocatorClosed", err)
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.violation != "" {
				t.Fatal(m.violation)
			}
			for id := pagefile.FirstID; id < m.hw; id++ {
				if !m.live[id] && !m.free[id] {
					t.Fatalf("id %d below the high-water %d is neither live nor free after Close: leaked", id, m.hw)
				}
			}
			env.Logf("ids: high-water %d, %d live, %d free", m.hw, len(m.live), len(m.free))
		})
	}
}
