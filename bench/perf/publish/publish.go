// Package publish turns the sample output of the mixed load-test script
// (bench/perf/scripts/mixed/loadtest.bench, run by gograph-bench sample) into
// the release load-test section of docs/benchmarks/<version>.md: latency and
// throughput at 1, 8, 64, 256 and 1024 goroutines, generated from sampled
// data and never transcribed by hand. It fills the gap of the Lucene
// benchmark study §9.4 (no report adequate for a release; Lucene 10.6.0,
// /Volumes/DataAUX/refs/lucene-benchmark-study.md).
//
// Responsibility: read a sample directory (processes.tsv, p<i>/header.json,
// p<i>/records.jsonl), derive per process, level and operation class the
// throughput and exact latency quantiles, hand the cross-process medians and
// confidence intervals to the external benchstat binary, and write one
// Markdown section. It runs no workload, spawns no gograph-bench process and
// never decides what a release ships.
//
// Figures, per process (the sampling unit, as in bench/perf/sample):
//
//   - throughput of a class (read, write) at a level: the class's executions
//     divided by the wall time of the level's parallel sequence record;
//   - p50, p99, p999: exact nearest-rank quantiles of the elapsed time of
//     every execution of the class;
//   - B/op and allocs/op: of the level's parallel sequence record, so of
//     reads, writes and the background checkpoint together, because the
//     allocation counters are process-wide;
//   - peak RSS: of the whole process (every level), from processes.tsv.
//
// The section reports the median over processes of each figure and the 95 %
// confidence interval of each throughput, both computed by benchstat.
//
// Concurrency: every function is safe for concurrent use with distinct
// output files; they share no state.
package publish

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Levels are the published concurrency levels (CLAUDE.md, Acceptance gates:
// latency and throughput at 1, 8, 64, 256 and 1024 goroutines).
var Levels = [...]int{1, 8, 64, 256, 1024}

// Section markers delimit the generated section inside a release file, so a
// later publish replaces it in place.
const (
	BeginMarker = "<!-- gograph-bench publish begin -->"
	EndMarker   = "<!-- gograph-bench publish end -->"
)

// Errors returned by Run and Generate.
var (
	// ErrInvalid reports a sample directory that is not a complete, successful
	// sample of the mixed load-test script.
	ErrInvalid = errors.New("publish: invalid sample directory")
	// ErrMissingLevel reports a published level without read, write or
	// parallel-sequence records in some process; it wraps ErrInvalid.
	ErrMissingLevel = fmt.Errorf("%w: missing level", ErrInvalid)
)

// releaseRE matches a release version: vMAJOR.MINOR.PATCH with an optional
// pre-release suffix.
var releaseRE = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$`)

// ValidRelease reports whether v is a release version vX.Y.Z[-suffix].
func ValidRelease(v string) bool { return releaseRE.MatchString(v) }

// Options configures Run and Generate.
//
// Options is plain data, safe for concurrent reads.
type Options struct {
	// Samples is the sample output directory of the mixed script.
	Samples string
	// Release is the version the section is published for (vX.Y.Z).
	Release string
	// Out is the Markdown file that receives the section (Run only).
	Out string
	// Benchstat is the benchstat binary.
	Benchstat string
	// Command is the publish command line as invoked, quoted in the section.
	Command string
}

// Run generates the section and writes it to o.Out: a missing file is
// created; an existing one has the region between BeginMarker and EndMarker
// replaced, or the section appended when it has no markers. The file is
// replaced atomically (temporary file and rename in its directory).
func Run(ctx context.Context, o *Options) error {
	sec, err := Generate(ctx, o)
	if err != nil {
		return err
	}
	return writeSection(o.Out, sec)
}

// Generate reads o.Samples and returns the Markdown section, markers
// included. A level of Levels missing from any process returns
// ErrMissingLevel naming the level and the process.
func Generate(ctx context.Context, o *Options) ([]byte, error) {
	if !ValidRelease(o.Release) {
		return nil, fmt.Errorf("publish: release %q is not vX.Y.Z", o.Release)
	}
	sd, err := readSampleDir(o.Samples)
	if err != nil {
		return nil, err
	}
	if err := checkProcs(sd); err != nil {
		return nil, err
	}
	st, err := summarise(ctx, o.Benchstat, sd)
	if err != nil {
		return nil, err
	}
	return render(o, sd, st)
}

// checkProcs requires every published level in every process, the same
// executions per level in every process, and headers describing the same
// script, code and toolchain.
func checkProcs(sd *sampleDir) error {
	first := sd.procs[0]
	for _, p := range sd.procs {
		for _, w := range Levels {
			l := p.levels[w]
			switch {
			case l == nil:
				return fmt.Errorf("%w: level %d goroutines has no records in %s", ErrMissingLevel, w, p.label)
			case len(l.read) == 0:
				return fmt.Errorf("%w: level %d goroutines has no read records in %s", ErrMissingLevel, w, p.label)
			case len(l.write) == 0:
				return fmt.Errorf("%w: level %d goroutines has no write records in %s", ErrMissingLevel, w, p.label)
			case l.parRecs == 0 || l.parNs <= 0:
				return fmt.Errorf("%w: level %d goroutines has no %s record in %s", ErrMissingLevel, w, p.parPath, p.label)
			}
			f := first.levels[w]
			if len(l.read) != len(f.read) || len(l.write) != len(f.write) {
				return fmt.Errorf("%w: level %d goroutines: %d reads and %d writes in %s, %d and %d in %s",
					ErrInvalid, w, len(f.read), len(f.write), first.label, len(l.read), len(l.write), p.label)
			}
		}
		h, fh := &p.header, &first.header
		for _, c := range [][3]string{
			{"script sha256", fh.ScriptSHA256, h.ScriptSHA256},
			{"commit", fh.Commit, h.Commit},
			{"go", fh.GoVersion, h.GoVersion},
			{"platform", fh.GOOS + "/" + fh.GOARCH, h.GOOS + "/" + h.GOARCH},
		} {
			if c[1] != c[2] {
				return fmt.Errorf("%w: %s %s in %s, %s in %s", ErrInvalid, c[0], c[1], first.label, c[2], p.label)
			}
		}
	}
	return nil
}

// writeSection writes sec into path as Run documents.
func writeSection(path string, sec []byte) (err error) {
	old, err := os.ReadFile(path) //nolint:gosec // G304: the caller's output file
	var out []byte
	switch {
	case errors.Is(err, fs.ErrNotExist):
		out = sec
	case err != nil:
		return err
	default:
		s := string(old)
		b := strings.Index(s, BeginMarker)
		e := strings.Index(s, EndMarker)
		if b >= 0 && e > b {
			rest := s[e+len(EndMarker):]
			rest = strings.TrimPrefix(rest, "\n")
			out = []byte(s[:b] + string(sec) + rest)
		} else {
			if s != "" && !strings.HasSuffix(s, "\n") {
				s += "\n"
			}
			if s != "" {
				s += "\n"
			}
			out = []byte(s + string(sec))
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp.Name()) // best effort; the write already failed and is reported
		}
	}()
	if _, err := tmp.Write(out); err != nil {
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Chmod(0o644); err != nil { // a documentation file, readable by everyone
		return errors.Join(err, tmp.Close())
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
