package pagefile_test

import (
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw/conform/fsconf"
	"github.com/FlavioCFOliveira/GoGraph/store/pagefile"
)

func TestMain(m *testing.M) { testfw.Main(m) }

// TestOSFSConformance runs the data-file seam's conformance suite over the
// production filesystem, OSFS, in a fresh directory of the test medium.
func TestOSFSConformance(t *testing.T) {
	testfw.Begin(t)
	fsconf.RunPageFS(t, func(_ *testing.T, env *testfw.Env) (pagefile.FS, string) {
		return pagefile.NewOSFS(nil), env.TempDir()
	}, fsconf.Caps{Symlinks: true, PermissionBits: true, DirFS: true})
}
