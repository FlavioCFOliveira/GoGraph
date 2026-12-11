package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/FlavioCFOliveira/GoGraph/bench/perf/publish"
	"github.com/FlavioCFOliveira/GoGraph/bench/perf/sample"
)

// publishCmd writes the release load-test section of a sample directory of
// the mixed script into a Markdown file.
func publishCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := newFlags("publish", stderr)
	samples := fs.String("samples", "", "sample output directory of bench/perf/scripts/mixed/loadtest.bench")
	release := fs.String("release", "", "release version vX.Y.Z")
	out := fs.String("out", "", "Markdown file that receives the section (docs/benchmarks/<version>.md)")
	benchstat := fs.String("benchstat", "", "benchstat binary (default: PATH, then $GOPATH/bin, $HOME/go/bin)")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w: publish: %w", ErrUsage, err)
	}
	if fs.NArg() != 0 || *samples == "" || *release == "" || *out == "" {
		return fmt.Errorf("%w: publish takes -samples, -release and -out and no arguments; usage: see below", ErrUsage)
	}
	if !publish.ValidRelease(*release) {
		return fmt.Errorf("%w: -release %q is not vX.Y.Z", ErrUsage, *release)
	}
	if fi, err := os.Stat(*samples); err != nil || !fi.IsDir() {
		return fmt.Errorf("%w: -samples %q is not a directory", ErrUsage, *samples)
	}
	bs, err := sample.FindBenchstat(*benchstat)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrUsage, err)
	}
	cmd := []string{"gograph-bench", "publish", "-samples", *samples, "-release", *release, "-out", *out}
	if err := publish.Run(ctx, &publish.Options{
		Samples: *samples, Release: *release, Out: *out, Benchstat: bs, Command: strings.Join(cmd, " "),
	}); err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "wrote the %s load-test section to %s\n", *release, *out)
	return err
}
