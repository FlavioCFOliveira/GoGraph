package content_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func statOS(path string) (int64, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// TestContentDetectors injects one defect at a time and requires the campaign that must see it
// to report it. Each campaign passes without a defect in its own test. A defect strikes only
// what the drawn load meets, so a campaign gets a few attempts; it never may pass them all.
func TestContentDetectors(t *testing.T) {
	const attempts = 5
	for _, c := range []struct {
		name string
		run  func(ctx context.Context, t *testing.T, env *testfw.Env) error
	}{
		{"power-loss/log-fsync-lies", func(ctx context.Context, t *testing.T, env *testfw.Env) error {
			_, err := powerLoss(ctx, env, drawOptions(t, env, 256), syncLies)
			return err
		}},
		{"no-room/refused-write-reports-success", func(ctx context.Context, t *testing.T, env *testfw.Env) error {
			_, err := noRoom(ctx, env, drawOptions(t, env, 64), refusalSwallowed)
			return err
		}},
		{"larger-than-cache/page-write-dropped", func(ctx context.Context, _ *testing.T, env *testfw.Env) error {
			_, err := large(ctx, env, filepath.Join(env.TempDir(), "store"), 16<<20, 800, time.Second, writeDropped)
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			for range attempts {
				env := testfw.Begin(t)
				ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
				err := c.run(ctx, t, env)
				cancel()
				if err != nil {
					t.Logf("reported: %s", clip(err.Error()))
					return
				}
			}
			t.Fatalf("%d runs with the defect reported nothing", attempts)
		})
	}
}
