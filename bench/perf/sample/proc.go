package sample

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/report"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/stats"
)

// waitDelay bounds how long a cancelled child may take to exit after its
// interrupt before it is killed.
const waitDelay = 30 * time.Second

// tailBytes bounds the part of a failed child's stderr quoted in the error.
const tailBytes = 2048

// procSpec is one child process.
type procSpec struct {
	label string
	path  string
	args  []string
	dir   string
	env   []string
	// tmp is created before the child starts and removed after it ends.
	tmp string
	// stdout receives the child's stdout; stderr its stderr, or stdout too
	// when empty.
	stdout, stderr string
}

// procResult describes one finished child.
type procResult struct {
	label      string
	binary     string
	exit       int
	wall       time.Duration
	peakRSS    int64
	loadBefore []float64
	loadAfter  []float64
}

func (r *procResult) line() string {
	return fmt.Sprintf("%-24s exit %d  %s  peak RSS %d bytes", r.label, r.exit, r.wall, r.peakRSS)
}

// runProc runs s to completion. Cancelling ctx interrupts the child (SIGINT)
// and kills it after waitDelay.
func runProc(ctx context.Context, s *procSpec) (res procResult, err error) {
	res = procResult{label: s.label, binary: s.path, exit: -1}
	if err := os.MkdirAll(s.tmp, 0o750); err != nil {
		return res, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(s.tmp)) }()
	out, err := os.Create(s.stdout)
	if err != nil {
		return res, err
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	errW, errPath := out, s.stdout
	if s.stderr != "" {
		if errW, err = os.Create(s.stderr); err != nil {
			return res, err
		}
		errPath = s.stderr
		defer func() { err = errors.Join(err, errW.Close()) }()
	}
	cmd := exec.CommandContext(ctx, s.path, s.args...) //nolint:gosec // G204: the binary and arguments are the caller's benchmark invocation
	cmd.Dir, cmd.Env, cmd.Stdout, cmd.Stderr = s.dir, s.env, out, errW
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = waitDelay
	res.loadBefore = report.LoadAvg()
	start := time.Now()
	runErr := cmd.Run()
	res.wall = time.Since(start)
	res.loadAfter = report.LoadAvg()
	if ps := cmd.ProcessState; ps != nil {
		res.exit = ps.ExitCode()
		res.peakRSS, _ = stats.PeakRSS(ps) // zero when the platform reports no usage
	}
	if ctx.Err() != nil {
		return res, fmt.Errorf("%s: %w", s.label, context.Cause(ctx))
	}
	if runErr != nil {
		return res, fmt.Errorf("%w: %s exited %d (%w); log %s:\n%s", ErrChildFailed, s.label, res.exit, runErr, errPath, tail(errPath))
	}
	return res, nil
}

// tail returns the last tailBytes of the file at path, or a note when it
// cannot be read.
func tail(path string) string {
	f, err := os.Open(path) //nolint:gosec // G304: the child's own log file
	if err != nil {
		return "(log unreadable: " + err.Error() + ")"
	}
	defer f.Close() //nolint:errcheck // read-only file
	if fi, err := f.Stat(); err == nil && fi.Size() > tailBytes {
		if _, err := f.Seek(-tailBytes, io.SeekEnd); err != nil {
			return "(log unreadable: " + err.Error() + ")"
		}
	}
	b, err := io.ReadAll(io.LimitReader(f, tailBytes))
	if err != nil {
		return "(log unreadable: " + err.Error() + ")"
	}
	return strings.TrimRight(string(b), "\n")
}

// writeProcesses writes processes.tsv: the runtime settings as a comment,
// then one row per child. wall_s is the child's wall time in seconds and the
// load averages are written exactly (shortest decimal of the float64).
func writeProcesses(path string, c *Config, results []procResult) (err error) {
	f, err := os.Create(path) //nolint:gosec // G304: the caller's out directory
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	w := bufio.NewWriter(f)
	pf(w, "# %s\nprocess\tbinary\texit\twall_s\tpeak_rss_bytes\tload1_before\tload1_after\n", c.settings())
	load1 := func(l []float64) string {
		if len(l) == 0 {
			return "-"
		}
		return strconv.FormatFloat(l[0], 'f', -1, 64)
	}
	for i := range results {
		r := &results[i]
		pf(w, "%s\t%s\t%d\t%s\t%d\t%s\t%s\n", r.label, r.binary, r.exit, strconv.FormatFloat(r.wall.Seconds(), 'f', -1, 64), r.peakRSS, load1(r.loadBefore), load1(r.loadAfter))
	}
	return w.Flush()
}

// pf prints to a buffered writer. bufio.Writer errors are sticky and
// returned by Flush, which every caller checks.
func pf(w *bufio.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...) // sticky; reported by Flush
}
