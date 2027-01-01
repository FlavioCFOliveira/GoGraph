package wal

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// member4250 is a commit in a group. Its owner and the leader that publishes it write its fields.
type member4250 struct {
	w         *Writer
	lsn       int64
	published int
	early     bool // published before its record was durable
	returned  *atomic.Int32
	seen      int32 // owners that had returned when it was published
	groups    *atomic.Int32
	panics    bool   // PublishGroup of this leader panics after the first member
	inside    func() // runs in PublishGroup of this leader, after all members are published
}

func (m *member4250) PublishGroup(ms []GroupMember) {
	m.groups.Add(1)
	for i, x := range ms {
		o := x.(*member4250)
		o.published++
		o.early = o.lsn > o.w.DurablePos()
		o.seen = o.returned.Load()
		if m.panics && i == 0 {
			panic("publication")
		}
	}
	if m.inside != nil {
		m.inside()
	}
}

// round4250 runs a round of n committers whose leader blocks in its fsync, which returns syncErr, until all others
// are parked. It returns the members, the leader first, with the error of each.
func round4250(t *testing.T, n int, syncErr error, panics bool, inside func(*Writer)) (*Writer, []*member4250, []error) {
	t.Helper()
	fsys := newSyncSeamFS()
	w := openSeamWriter(t, fsys, v5Path(t))
	entered, gate := make(chan int, 1), newSyncGate()
	fsys.setHook(gatedHook(t, entered, []*syncGate{gate}, []error{syncErr}))
	var returned, groups atomic.Int32
	ms, errs, done := make([]*member4250, n), make([]error, n), make(chan struct{}, n)
	for i := range ms { // every record is there before the leader writes the log
		ms[i] = &member4250{w: w, lsn: appendSys(t, w, uint64(i)), returned: &returned, groups: &groups, panics: panics}
	}
	if inside != nil {
		ms[0].inside = func() { inside(w) }
	}
	for i := range ms {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					errs[i] = errors.New("panicked")
				}
				returned.Add(1)
				done <- struct{}{}
			}()
			errs[i] = w.SyncMember(ms[i].lsn, ms[i])
		}()
		if i == 0 {
			awaitEntered(t, entered, 1)
		}
	}
	waitParked(t, w, n-1)
	gate.open()
	for range ms {
		<-done
	}
	return w, ms, errs
}

// TestGroupIsPublishedByItsLeader: the leader of a round publishes the commits of the round, once, after
// their records are durable and before any of their owners goes on. Each follower sleeps once.
func TestGroupIsPublishedByItsLeader(t *testing.T) {
	testfw.Begin(t)
	const n = 6
	w, ms, errs := round4250(t, n, nil, false, nil)
	for i, m := range ms {
		if errs[i] != nil || m.published != 1 || m.early || m.seen != 0 {
			t.Errorf("commit %d: %v, published %d times, before it was durable %t, after %d owners had gone on", i, errs[i], m.published, m.early, m.seen)
		}
	}
	if g, s := ms[0].groups.Load(), w.GroupStats(); g != 1 || s != (GroupStats{Parks: n - 1, Published: n}) {
		t.Errorf("%d publications, %+v, want one of %d commits and %d sleeps", g, s, n, n-1)
	}
}

// TestNothingIsPublishedBeforeItsFsync: commits gather during one round, and the next covers them all. While its fsync is
// running, with all their records written, none is published and no owner goes on.
func TestNothingIsPublishedBeforeItsFsync(t *testing.T) {
	testfw.Begin(t)
	const n = 6
	fsys := newSyncSeamFS()
	w := openSeamWriter(t, fsys, v5Path(t))
	entered, gates := make(chan int, 2), []*syncGate{newSyncGate(), newSyncGate()}
	fsys.setHook(gatedHook(t, entered, gates, []error{nil, nil}))
	first := syncAsync(w, appendSys(t, w, 100))
	awaitEntered(t, entered, 1)
	var returned, groups atomic.Int32
	ms, done := make([]*member4250, n), make(chan error, n)
	for i := range ms {
		ms[i] = &member4250{w: w, lsn: appendSys(t, w, uint64(i)), returned: &returned, groups: &groups}
		go func() {
			err := w.SyncMember(ms[i].lsn, ms[i])
			returned.Add(1)
			done <- err
		}()
	}
	waitParked(t, w, n)
	gates[0].open()
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	awaitEntered(t, entered, 2) // every record is in the file
	if g, r := groups.Load(), returned.Load(); g != 0 || r != 0 {
		t.Errorf("%d publications and %d owners gone on before the fsync has ended", g, r)
	}
	gates[1].open()
	for range ms {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	for i, m := range ms {
		if m.published != 1 || m.early {
			t.Errorf("commit %d: published %d times, before it was durable %t", i, m.published, m.early)
		}
	}
}

// TestFailedRoundPublishesNothing: after a failed fsync no commit is published, and each owner learns of it.
func TestFailedRoundPublishesNothing(t *testing.T) {
	testfw.Begin(t)
	_, ms, errs := round4250(t, 5, errors.New("injected"), false, nil)
	for i, m := range ms {
		if !errors.Is(errs[i], ErrDurabilityFailed) || m.published != 0 {
			t.Errorf("commit %d: %v, published %d times", i, errs[i], m.published)
		}
	}
}

// TestPanicInAGroupReachesItsLeaderOnly: a panic of the publication goes to the leader. The others are woken with
// a durable record, and learn from their member that nobody has published it.
func TestPanicInAGroupReachesItsLeaderOnly(t *testing.T) {
	testfw.Begin(t)
	_, ms, errs := round4250(t, 5, nil, true, nil)
	published := 0
	for i, m := range ms {
		published += m.published
		if (errs[i] != nil) != (i == 0) {
			t.Errorf("commit %d ended with %v", i, errs[i])
		}
	}
	if published != 1 {
		t.Errorf("%d commits published before the panic, want 1", published)
	}
}

// TestLoneCommitIsLeftToItsOwner: a round of one commit, and a commit that an earlier fsync covers, publish
// nothing.
func TestLoneCommitIsLeftToItsOwner(t *testing.T) {
	testfw.Begin(t)
	w := openSeamWriter(t, newSyncSeamFS(), v5Path(t))
	m := &member4250{w: w, lsn: appendSys(t, w, 1), returned: new(atomic.Int32), groups: new(atomic.Int32)}
	for range 2 {
		if err := w.SyncMember(m.lsn, m); err != nil {
			t.Fatal(err)
		}
	}
	if m.groups.Load() != 0 || w.GroupStats() != (GroupStats{}) {
		t.Errorf("%d publications, %+v, want none", m.groups.Load(), w.GroupStats())
	}
}

// TestFollowersSleepUntilAllIsPublished: while the leader is still publishing, no follower has been woken: it would publish
// its commit a second time, beside the leader.
func TestFollowersSleepUntilAllIsPublished(t *testing.T) {
	testfw.Begin(t)
	const n = 5
	asleep := -1
	_, ms, _ := round4250(t, n, nil, false, func(w *Writer) { asleep, _ = parkedNow(w) })
	if asleep != n-1 {
		t.Errorf("%d of %d followers sleep at the end of the publication", asleep, n-1)
	}
	for i, m := range ms {
		if m.published != 1 {
			t.Errorf("commit %d is published %d times", i, m.published)
		}
	}
}

// TestLeaderBehindAFailedFsyncPublishesNothing: a round goes over the end of a segment. The fsync of that segment makes the records of
// the followers durable, and the one of the next segment, which holds the record of the leader, fails. The
// leader publishes nothing, itself least of all; the followers learn that their commits are durable and not published.
func TestLeaderBehindAFailedFsyncPublishesNothing(t *testing.T) {
	testfw.Begin(t)
	fsys := newSyncSeamFS()
	w, err := OpenFSWithOptions(fsys, v5Path(t), Options{FrameVersion: PagedVersion, BufferBytes: MinBufferBytes, SegmentSize: MinSegmentSize})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() }) // the writer is poisoned
	var returned, groups atomic.Int32
	member := func(id uint64) *member4250 {
		lsn, err := w.AppendRecord(v5SysRecord(t, id, 64<<10))
		if err != nil {
			t.Fatal(err)
		}
		return &member4250{w: w, lsn: lsn, returned: &returned, groups: &groups}
	}
	planned := func() bool { _, ok := w.pl.firstBound(); return ok }
	var ms []*member4250
	for id := uint64(1); !planned(); id++ {
		ms = append(ms, member(id))
	}
	leader, followers := ms[len(ms)-1], ms[len(ms)-4:len(ms)-1]
	entered, gate := make(chan int, 2), newSyncGate()
	open := newSyncGate()
	open.open()
	fsys.setHook(gatedHook(t, entered, []*syncGate{gate, open}, []error{nil, errors.New("injected")}))
	led := make(chan error, 1)
	go func() { led <- w.SyncMember(leader.lsn, leader) }()
	awaitEntered(t, entered, 1) // the fsync of the segment that ends
	done := make(chan error, len(followers))
	for _, m := range followers {
		go func() { done <- w.SyncMember(m.lsn, m) }()
	}
	waitParked(t, w, len(followers))
	gate.open()
	if err := <-led; !errors.Is(err, ErrDurabilityFailed) {
		t.Errorf("the leader: %v, want the failed fsync", err)
	}
	for range followers {
		if err := <-done; err != nil {
			t.Errorf("a follower whose record is durable: %v", err)
		}
	}
	if leader.lsn <= w.DurablePos() || followers[2].lsn > w.DurablePos() {
		t.Fatalf("durable to %d, leader %d, followers to %d: not the case to test", w.DurablePos(), leader.lsn, followers[2].lsn)
	}
	for _, m := range append(followers, leader) {
		if m.published != 0 {
			t.Errorf("the commit at %d is published", m.lsn)
		}
	}
}
