package endurance_test

// The parent: it plans the lives, runs them and judges the samples.
//
// Layer: short (a few seconds); soak (two minutes); any duration with
// GOGRAPH_ENDURANCE.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/internal/subproc"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

const (
	envDuration = "GOGRAPH_ENDURANCE"
	envMix      = "GOGRAPH_ENDURANCE_MIX"
	envDir      = "GOGRAPH_ENDURANCE_DIR"
	envMaxDisk  = "GOGRAPH_ENDURANCE_MAXDISK"
	envMaxWrite = "GOGRAPH_ENDURANCE_MAXWRITE"

	shortDuration = 5 * time.Second
	soakDuration  = 2 * time.Minute
)

// measure is one judged column.
type measure struct {
	column  int
	perLife bool // a new process starts it again; else the run is one series
	limit   limit
}

func measures(m mix) []measure {
	const mib = 1 << 20
	return []measure{
		{colHeap, true, limit{8 * mib, 0.10}},
		{colRSS, true, limit{48 * mib, 0.10}},
		{colGoroutines, true, limit{8, 0.10}},
		{colFiles, true, limit{8, 0.10}},
		{colUndoLive, true, limit{64 * mib, 0.25}},
		{colPurgeLag, true, limit{50_000, 0.50}},
		{colPages, false, limit{16 * mib, 0.05}},
		{colWAL, false, limit{float64(m.checkpoint), 0.25}},
	}
}

// spec is one run of the battery.
type spec struct {
	mix, fault, dir string
	duration        time.Duration
	seed            uint64
	maxDisk         int64
	maxWrite        int64    // 0 for no limit
	lives           []config // the plan
}

// outcome is what a run found.
type outcome struct {
	failure string // of a life, empty for none
	grows   []string
	judged  int // measures of the process that were judged
	report  strings.Builder
}

// plan returns the lives of a run: short ones that are killed, then two long ones,
// of which one is killed and the last ends cleanly. The long ones show growth.
func plan(d time.Duration) []config {
	if d < time.Minute {
		return []config{{RunFor: d / 3, Kill: true, Reopens: 1}, {RunFor: d * 2 / 3, Reopens: 1}}
	}
	var lives []config
	each := min(max(d/48, 10*time.Second), 5*time.Minute)
	for range d / 4 / each {
		lives = append(lives, config{RunFor: each, Kill: true})
	}
	long := config{RunFor: d * 3 / 8, Reopens: int(min(max(d*3/8/(20*time.Minute), 1), 8))}
	last := long
	long.Kill = true
	return append(lives, long, last)
}

// run runs the battery in s.dir, which holds the store and the results.
func run(t *testing.T, r *rand.Rand, s *spec) *outcome {
	t.Helper()
	out := &outcome{}
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, "samples.csv"), []byte(strings.Join(columnNames[:], ",")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	begin := time.Now()
	for i := range s.lives {
		c := &s.lives[i]
		c.Dir, c.Out, c.Seed, c.Mix, c.Fault, c.Life = filepath.Join(s.dir, "store"), s.dir, s.seed, s.mix, s.fault, i
		c.Start, c.MaxDisk, c.MaxWrite, c.Duration = begin, s.maxDisk, s.maxWrite, s.duration
		c.Sample = max(c.RunFor/300, 50*time.Millisecond)
		// The kill falls anywhere in the last tenth.
		if out.failure = oneLife(t, c, c.RunFor-time.Duration(r.Int64N(int64(c.RunFor)/10))); out.failure != "" {
			return out
		}
		if _, err := os.Stat(c.limitPath()); err == nil {
			fmt.Fprintf(&out.report, "ended after life %d and %v: the write limit is reached\n", i, time.Since(begin).Round(time.Second))
			break
		}
	}
	judgeRun(t, s, out)
	return out
}

// oneLife runs a life and returns its failure.
func oneLife(t *testing.T, c *config, killAfter time.Duration) string {
	t.Helper()
	if err := os.Remove(c.runningPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(c.Out, "life.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context()) // its end sends SIGKILL
	defer cancel()
	done := make(chan struct{})
	killer := make(chan struct{})
	go func() {
		defer close(killer)
		if !c.Kill {
			return
		}
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		var kill <-chan time.Time
		for {
			select {
			case <-done:
				return
			case <-kill:
				cancel()
				return
			case <-tick.C:
				if _, err := os.Stat(c.runningPath()); err == nil {
					tick.Stop()
					kill = time.After(killAfter)
				}
			}
		}
	}()
	_, stderr, err := subproc.RunCtx(ctx, t, lifeMode, path)
	close(done)
	<-killer
	if c.Kill && killedBySIGKILL(err) && ctx.Err() != nil {
		return ""
	}
	_, full := os.Stat(c.limitPath())
	if err == nil && (!c.Kill || full == nil) {
		return ""
	}
	return fmt.Sprintf("life %d ended with %v\n%s", c.Life, err, stderr)
}

func killedBySIGKILL(err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	return ok && ws.Signaled() && ws.Signal() == syscall.SIGKILL
}

// judgeRun judges every measure and writes verdict.txt.
func judgeRun(t *testing.T, s *spec, out *outcome) {
	t.Helper()
	rows, err := readSamples(filepath.Join(s.dir, "samples.csv"))
	if err != nil {
		t.Fatal(err)
	}
	byLife := map[int][][columns]float64{}
	for i := range rows {
		n := int(rows[i][colLife])
		byLife[n] = append(byLife[n], rows[i])
	}
	fmt.Fprintf(&out.report, "seed %016X, mix %s, %v, %d samples, %d lives\n", s.seed, s.mix, s.duration, len(rows), len(byLife))
	one := func(name string, m measure, rows [][columns]float64) {
		ts, ys := make([]time.Duration, 0, len(rows)), make([]float64, 0, len(rows))
		for i := range rows {
			ts, ys = append(ts, time.Duration(rows[i][colTime]*float64(time.Second))), append(ys, rows[i][m.column])
		}
		g, ok := judge(ts, ys, m.limit)
		if !ok {
			return // counted below
		}
		if m.perLife {
			out.judged++
		}
		line := fmt.Sprintf("%-8s %-16s %v", name, columnNames[m.column], &g)
		fmt.Fprintln(&out.report, line)
		if g.grows {
			out.grows = append(out.grows, line)
		}
	}
	for _, m := range measures(mixes()[s.mix]) {
		if !m.perLife {
			one("run", m, rows)
			continue
		}
		for _, n := range slices.Sorted(maps.Keys(byLife)) {
			one("life "+strconv.Itoa(n), m, byLife[n])
		}
	}
	for _, c := range []int{colWrites, colWriteP50, colWriteP99, colReads, colReadP50, colReadP99, colSyncs, colCheckpointMS} {
		q := func(rows [][columns]float64) float64 {
			ys := make([]float64, 0, len(rows))
			for i := range rows {
				ys = append(ys, rows[i][c])
			}
			return median(ys)
		}
		if n := len(rows) / 4; n > 0 {
			fmt.Fprintf(&out.report, "%-25s first quarter %.4g, last quarter %.4g (not judged)\n", columnNames[c], q(rows[:n]), q(rows[3*n:]))
		}
	}
	if err := os.WriteFile(filepath.Join(s.dir, "verdict.txt"), []byte(out.report.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

// readSamples reads the samples; the line that a kill cut short is left out.
func readSamples(path string) (rows [][columns]float64, err error) {
	f, err := os.Open(path) //nolint:gosec // G304: a path of the test
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	sc := bufio.NewScanner(f)
	sc.Scan() // the names
lines:
	for sc.Scan() {
		fields := strings.Split(sc.Text(), ",")
		if len(fields) != columns {
			continue
		}
		var row [columns]float64
		for i, s := range fields {
			if row[i], err = strconv.ParseFloat(s, 64); err != nil {
				continue lines
			}
		}
		rows = append(rows, row)
	}
	return rows, sc.Err()
}

// TestEndurance runs the load for the duration of the layer or of
// GOGRAPH_ENDURANCE and requires every check to hold and no measure to grow. A run
// under a minute judges the growth of goroutines and open files only.
func TestEndurance(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	s := &spec{duration: shortDuration, seed: r.Uint64(), maxDisk: 20 << 30, mix: os.Getenv(envMix), dir: os.Getenv(envDir)}
	if testfw.Layer() != testfw.Short {
		s.duration = soakDuration
	}
	v, asked := os.LookupEnv(envDuration)
	if asked {
		d, err := time.ParseDuration(v)
		if err != nil || d < time.Second {
			t.Fatalf("%s=%q is no duration of at least 1s", envDuration, v)
		}
		s.duration = d
	}
	for name, limit := range map[string]*int64{envMaxDisk: &s.maxDisk, envMaxWrite: &s.maxWrite} {
		if v := os.Getenv(name); v != "" {
			n, err := strconv.ParseInt(v, 10, 32)
			if err != nil || n < 1 {
				t.Fatalf("%s=%q is no number of GiB", name, v)
			}
			*limit = n << 30
		}
	}
	names := slices.Sorted(maps.Keys(mixes()))
	if s.mix == "" {
		s.mix = names[r.IntN(len(names))]
	} else if !slices.Contains(names, s.mix) {
		t.Fatalf("%s=%q is none of %v", envMix, s.mix, names)
	}
	if s.dir == "" {
		s.dir = env.TempDir()
	} else if left, err := os.ReadDir(s.dir); err == nil && len(left) > 0 || err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s=%q must be an empty or absent directory (%d entries, %v)", envDir, s.dir, len(left), err)
	}
	env.AddNote("mix=" + s.mix)
	s.lives = plan(s.duration)
	out := run(t, r, s)
	t.Logf("results in %s\n%s", s.dir, out.report.String())
	if out.failure != "" {
		t.Fatal(out.failure)
	}
	for _, g := range out.grows {
		// Seconds are too short for the rest, which depends on when a checkpoint or a
		// garbage collection falls.
		if s.duration >= time.Minute || strings.Contains(g, columnNames[colGoroutines]) || strings.Contains(g, columnNames[colFiles]) {
			t.Errorf("grows after the warm-up: %s", g)
		}
	}
	if out.judged == 0 && s.duration >= time.Minute {
		t.Error("too few samples: no measure of a process was judged")
	}
}

// TestChecksDetectDefects injects one defect at a time and requires the battery to
// report it: a defect of the data and a snapshot that stays open by a check that
// fails, a leak by the growth of its measure. It fails when the defect was not
// injected. A run without a defect is TestEndurance.
func TestChecksDetectDefects(t *testing.T) {
	testfw.Begin(t)
	for _, c := range []struct{ fault, fails, grows string }{
		{faultLostWrite, "FAILED read", ""}, // by the writer that reads back or by a reader
		{faultTornWrite, "FAILED read", ""},
		{faultSnapshot, "purge did not catch up", ""},
		{faultGoroutine, "", columnNames[colGoroutines]},
		{faultFile, "", columnNames[colFiles]},
		{faultHeap, "", columnNames[colHeap]},
	} {
		t.Run(c.fault, func(t *testing.T) {
			env := testfw.Begin(t)
			r := env.Rand()
			s := &spec{duration: 4 * time.Second, seed: r.Uint64(), maxDisk: 20 << 30, mix: "balanced", fault: c.fault, dir: env.TempDir()}
			s.lives = []config{{RunFor: s.duration, Samples: 3 * minSamples}}
			out := run(t, r, s)
			injected, err := os.ReadFile(filepath.Join(s.dir, "injected"))
			if err != nil {
				t.Fatalf("the defect was not injected, so the run proves nothing: %v\n%s", err, out.failure)
			}
			t.Logf("injected: %s", injected)
			grows := strings.Join(out.grows, "\n")
			if c.fails != "" {
				if !strings.Contains(out.failure, c.fails) {
					t.Fatalf("no check failed with %q: %s%s", c.fails, out.failure, out.report.String())
				}
				t.Logf("reported: %s", out.failure)
				return
			}
			if out.failure != "" || !strings.Contains(grows, c.grows) {
				t.Fatalf("no growth of %q was reported: %s%s", c.grows, out.failure, out.report.String())
			}
			t.Logf("reported: %s", grows)
		})
	}
}
