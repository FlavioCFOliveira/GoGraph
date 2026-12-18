package testfw

import (
	"fmt"
	"os"
	"regexp"
	"runtime"
	"strings"
)

// reportFailure is the last cleanup of every Env: when the test failed it
// counts the failure against the budget and writes the reproduce lines to
// standard error in one write, so parallel tests do not interleave them.
func (e *Env) reportFailure() {
	if !e.t.Failed() {
		return
	}
	failures.Add(1)
	// The write is best effort: a closed stderr leaves nothing to report to.
	_, _ = os.Stderr.WriteString(e.reproduceLines())
}

// reproduceLines renders the REPRODUCE and NOTE lines. Only knobs that differ
// from their defaults are printed.
func (e *Env) reproduceLines() string {
	var b strings.Builder
	fmt.Fprintf(&b, "REPRODUCE: %s=%016X:%016X", envSeed, e.cfg.Master, e.reproSeed)
	layer := Layer()
	if e.cfg.Multiplier != defaultMultiplier(layer) {
		fmt.Fprintf(&b, " %s=%d", envMultiplier, e.cfg.Multiplier)
	}
	if e.cfg.Iters != 1 {
		fmt.Fprintf(&b, " %s=%d", envIters, e.cfg.Iters)
	}
	// A layer reached through the environment rather than a recorded build
	// tag must be re-enabled through the environment.
	switch {
	case layer == Nightly && !tagNightly:
		b.WriteString(" " + nightlyEnvVar + "=1")
	case layer == Soak && !tagSoak && !tagNightly:
		b.WriteString(" " + soakEnvVar + "=1")
	}
	if e.cfg.Pin != "" {
		b.WriteString(" " + envPin + "=" + shellQuote(e.cfg.Pin))
	}
	b.WriteString(" go test -count=1 -race")
	if tags := buildTags(); len(tags) > 0 {
		b.WriteString(" -tags=" + strings.Join(tags, ","))
	}
	fmt.Fprintf(&b, " -run %s %s\n", shellQuote(runPattern(e.t.Name())), goTestTarget(e.importPath))

	fmt.Fprintf(&b, "NOTE: env %s %s/%s cpus=%d gomaxprocs=%d tmp=%s |",
		runtime.Version(), runtime.GOOS, runtime.GOARCH,
		runtime.NumCPU(), runtime.GOMAXPROCS(0), os.TempDir())
	if len(e.notes) > 0 {
		b.WriteString(" " + strings.Join(e.notes, "; "))
	}
	b.WriteByte('\n')
	return b.String()
}

// runPattern turns a test name into a -run pattern that selects exactly that
// test: each "/"-separated element is quoted and anchored (^TestX$/^sub$).
func runPattern(name string) string {
	parts := strings.Split(name, "/")
	for i, p := range parts {
		parts[i] = "^" + regexp.QuoteMeta(p) + "$"
	}
	return strings.Join(parts, "/")
}

// shellQuote wraps s in single quotes for a POSIX shell, escaping embedded
// single quotes, so a test name or pin value cannot break out of the command.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
