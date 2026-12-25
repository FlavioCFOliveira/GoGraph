// Command gograph-check checks a store directory, and repairs a damaged end of its
// write-ahead log.
//
// # Usage
//
//	gograph-check verify [-cross] [-memory-mib N] DIR
//	gograph-check cut-log DIR NEW-DIR
//
// verify reads the whole store and prints what is wrong with it. It writes nothing. With
// -cross it also checks the content against itself, which takes longer and needs memory in
// proportion to the store. A store that was not closed is recovered in memory first, as an open
// does, and judged by the result; -memory-mib bounds the memory for that (2048), and the command
// fails with status 2 when it is not enough.
//
// cut-log writes a copy of the store into NEW-DIR, which must be absent or empty, with the
// log cut where its intact part ends, prints the commits that are lost with it, and
// verifies the copy. It refuses damage that a cut cannot repair. DIR is never changed.
//
// No process may have the store open.
//
// Exit status: 0 the store is sound; 1 it is damaged; 2 the command could not run; 3 the
// copy is repaired and sound, and lacks records that may have been acknowledged commits.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/FlavioCFOliveira/GoGraph/store/check"
)

// Exit statuses.
const (
	exitSound   = 0
	exitDamaged = 1
	exitFailed  = 2
	exitLoss    = 3
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

const usage = "usage: gograph-check verify [-cross] [-memory-mib N] DIR\n       gograph-check cut-log DIR NEW-DIR"

// run is main's testable body.
func run(ctx context.Context, args []string, out, errw io.Writer) int {
	fail := func(err error) int {
		_, _ = fmt.Fprintf(errw, "gograph-check: %v\n", err) // nothing is left to report to
		return exitFailed
	}
	if len(args) == 0 {
		return fail(errors.New(usage))
	}
	fs := flag.NewFlagSet("gograph-check "+args[0], flag.ContinueOnError)
	fs.SetOutput(errw)
	fs.Usage = func() { _, _ = fmt.Fprintln(errw, usage); fs.PrintDefaults() }
	switch args[0] {
	case "verify":
		cross := fs.Bool("cross", false, "also check the content against itself")
		mib := fs.Int64("memory-mib", check.DefaultMemoryBytes>>20, "memory in MiB for the changes since the last checkpoint of a store that was not closed")
		if err := fs.Parse(args[1:]); err != nil {
			return exitFailed // the flag set has said why
		}
		if fs.NArg() != 1 {
			return fail(errors.New(usage))
		}
		if *mib < 1 || *mib > 1<<30 {
			return fail(fmt.Errorf("-memory-mib must be between 1 and %d", 1<<30))
		}
		rep, err := check.Verify(ctx, fs.Arg(0), check.VerifyOptions{CrossReferences: *cross, MemoryBytes: *mib << 20})
		if err != nil {
			return fail(err)
		}
		return printReport(out, errw, rep, "the store is sound")
	case "cut-log":
		if err := fs.Parse(args[1:]); err != nil {
			return exitFailed
		}
		if fs.NArg() != 2 {
			return fail(errors.New(usage))
		}
		rep, err := check.Repair(ctx, fs.Arg(0), fs.Arg(1), check.RepairOptions{CutLog: true})
		if errors.Is(err, check.ErrNotRepairable) {
			_, _ = fmt.Fprintf(errw, "gograph-check: %v\n", err)
			return exitDamaged
		}
		if err != nil {
			return fail(err)
		}
		if _, err := fmt.Fprint(out, rep); err != nil {
			return fail(err)
		}
		code := printReport(out, errw, rep.Verify, "the copy is sound, WITHOUT THE RECORDS NAMED ABOVE")
		if code == exitSound {
			code = exitLoss
		}
		return code
	}
	return fail(errors.New(usage))
}

// printReport writes rep and returns the exit status for it. sound is what it says about a
// store without findings.
func printReport(out, errw io.Writer, rep *check.VerifyReport, sound string) int {
	for _, f := range rep.Findings {
		note := ""
		if f.Harmless {
			note = " (harmless)"
		}
		if _, err := fmt.Fprintf(out, "%v%s\n", f, note); err != nil {
			_, _ = fmt.Fprintf(errw, "gograph-check: %v\n", err)
			return exitFailed
		}
	}
	if n := rep.StaleIndexEntries; n > 0 {
		if _, err := fmt.Fprintf(out, "%d stale index entries (harmless): queries reject them; docs/persistence.md says how to remove them\n", n); err != nil {
			_, _ = fmt.Fprintf(errw, "gograph-check: %v\n", err)
			return exitFailed
		}
	}
	code, state := exitSound, sound
	if rep.Recovered {
		state += " (it was not closed: an open recovers it, as this check did in memory)"
	}
	if !rep.OK() {
		code, state = exitDamaged, "THE STORE IS DAMAGED"
	}
	if rep.Truncated {
		state += "; there are more findings"
	}
	if _, err := fmt.Fprintf(out, "%s: %d pages and %d log records read, %d findings\n", state, rep.Pages, rep.Frames, len(rep.Findings)); err != nil {
		_, _ = fmt.Fprintf(errw, "gograph-check: %v\n", err)
		return exitFailed
	}
	return code
}
