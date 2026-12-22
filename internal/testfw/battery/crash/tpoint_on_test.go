//go:build gograph_testpoint

package crash_test

import (
	"math/rand/v2"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/tpoint"
)

// testPoints reports that the binary carries the gograph_testpoint tag: crash
// points may be named test points, and the cycles run one at a time.
const testPoints = true

// crashPoints are the production test points of store/wal, store/checkpoint
// and store/undo a paged store can reach (internal/testfw/tpoint package
// documentation); the legacy-migration points of store/wal are left out.
var crashPoints = []string{
	"wal.appendrun.frame-emitted",
	"wal.control-v2.renamed-pre-dirfsync",
	"wal.control-v2.tmp-pre-rename",
	"wal.control.renamed-pre-dirfsync",
	"wal.control.tmp-written-pre-rename",
	"wal.rollover.old-flushed-pre-fsync",
	"wal.rollover.switched-pre-first-frame",
	"wal.segment.spare-created-pre-dirfsync",
	"wal.sync.pre-datasync",
	"checkpoint.control-renamed-pre-dirfsync",
	"checkpoint.control-tmp-pre-rename",
	"checkpoint.unlink-done-pre-dirfsync",
	"checkpoint.unlink-partial",
	"checkpoint.paged.flushed",
	"checkpoint.paged.marked",
	"checkpoint.paged.recorded",
	"checkpoint.paged.synced",
	"undo.purge.advance-logged",
	"undo.purge.record-purged",
	"undo.rollback.clr-logged",
}

// installCrashPoint draws a test point and a hit number from r and installs a
// hook that calls kill on that hit, for the rest of t. It returns the point.
func installCrashPoint(t testing.TB, env *testfw.Env, r *rand.Rand, kill func()) string {
	t.Helper()
	point := testfw.Pick(r, crashPoints)
	hit := testfw.IntBetween(r, 1, 3)
	tpoint.Install(t, env, tpoint.FailAt(point, hit, kill))
	return point
}
