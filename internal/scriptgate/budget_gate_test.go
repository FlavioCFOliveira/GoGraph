package scriptgate

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// hardBudgetRe matches the Makefile's global hard-ceiling assignment. It is
// anchored at the start of a line so it cannot be satisfied by
// PKG_HARD_BUDGET_OVERRIDES, which also contains the string "HARD_BUDGET".
var hardBudgetRe = regexp.MustCompile(`(?m)^HARD_BUDGET\s*\??=\s*([0-9.]+)`)

// overridesRe captures the value of PKG_HARD_BUDGET_OVERRIDES.
var overridesRe = regexp.MustCompile(`(?m)^PKG_HARD_BUDGET_OVERRIDES\s*\??=\s*(.*)$`)

// TestShortLayerBudgetIsReadOnTheRoutineGate guards rmp #2577 and #2599:
// the per-package short-layer cost budget must be read by the gate every change
// actually takes, not by a target nobody runs.
//
// Both assertions fail on the tree this fixed, which is what makes them a
// regression test rather than a description:
//
//   - `test-short` did not pipe through scripts/pkg_time_budget.sh at all. The
//     script was reachable only from `test-short-timings`, which `make ci` does
//     not invoke, so the documented ceiling was enforced by nothing while the
//     package drifted — the former simulator package grew from 818 tests / 460.9 s on
//     2026-08-20 to 974 tests / 570.1 s on 2026-08-25, unremarked.
//   - `HARD_BUDGET` defaulted to 0, which scripts/pkg_time_budget.sh documents
//     as DISABLED. A ceiling of zero is not a strict ceiling, it is no ceiling,
//     and it reported success in exactly the same way as a passing one.
func TestShortLayerBudgetIsReadOnTheRoutineGate(t *testing.T) {
	makefile := readRepoFile(t, "Makefile")

	// 1. The budget script sits on the routine path, i.e. inside `test-short`'s
	//    own recipe — the target `ci` depends on. Checked against THIS recipe,
	//    not the whole file, so moving the script back to some other target
	//    fails here instead of passing on a file-wide mention.
	recipe, ok := makeRecipeFor(makefile, "test-short")
	if !ok {
		t.Fatalf("the Makefile no longer defines a `test-short` target")
	}
	if !strings.Contains(recipe, "scripts/pkg_time_budget.sh") {
		t.Errorf("the `test-short` recipe no longer pipes through "+
			"scripts/pkg_time_budget.sh, so nothing on the `make ci` path reads the "+
			"per-package cost budget and the ceiling is decoration again "+
			"(rmp #2577, #2599). Recipe is:\n%s", recipe)
	}

	// 2. The ceiling is actually set. `HARD_BUDGET=0` means disabled, so a
	//    zero here would leave the pipe in place and report nothing — the failure
	//    mode this test exists to make impossible.
	m := hardBudgetRe.FindStringSubmatch(makefile)
	if m == nil {
		t.Fatalf("the Makefile no longer assigns HARD_BUDGET; the budget script " +
			"would fall back to its own default of 0, which is DISABLED")
	}
	secs, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		t.Fatalf("HARD_BUDGET is not a number: %q", m[1])
	}
	if secs <= 0 {
		t.Errorf("HARD_BUDGET = %v, which scripts/pkg_time_budget.sh documents as "+
			"DISABLED: the budget check would run and report no breach", secs)
	}
}

// TestBudgetOverridesNameRealPackages keeps the per-package accommodations
// honest. Each override is a measured exception for ONE package; if that package
// is renamed or removed, the entry must go with it.
//
// A stale key is not inert. Keys match as a SUFFIX of the import path, so an
// entry left behind after a rename can start covering whatever package later
// happens to end with it — silently granting a ceiling nobody measured. This
// asserts every key still names a directory that exists.
func TestBudgetOverridesNameRealPackages(t *testing.T) {
	makefile := readRepoFile(t, "Makefile")
	m := overridesRe.FindStringSubmatch(makefile)
	if m == nil {
		t.Skip("PKG_HARD_BUDGET_OVERRIDES is not set; there is nothing to keep honest")
	}
	value := m[1]
	if i := strings.Index(value, "##"); i >= 0 {
		value = value[:i]
	}
	fields := strings.FieldsFunc(value, func(r rune) bool {
		return r == ' ' || r == '\t' || r == ','
	})
	if len(fields) == 0 {
		t.Fatalf("PKG_HARD_BUDGET_OVERRIDES is assigned but empty: %q", m[1])
	}
	for _, f := range fields {
		key, val, found := strings.Cut(f, "=")
		if !found || key == "" {
			t.Errorf("override %q is not a `path-suffix=seconds` pair", f)
			continue
		}
		if _, err := strconv.ParseFloat(val, 64); err != nil {
			t.Errorf("override %q has a non-numeric ceiling %q", f, val)
		}
		dir := filepath.Join(repoRoot(t), filepath.FromSlash(strings.TrimPrefix(key, "/")))
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			t.Errorf("override key %q does not name an existing package directory "+
				"(%s): a stale suffix key silently grants its ceiling to whatever "+
				"package later ends with it", key, dir)
		}
	}
}

// budgetFigureRe matches a per-package budget figure written as a duration in
// seconds — "60 s", "240s", "420 s" — the form the two documents used to state
// independently of each other.
var budgetFigureRe = regexp.MustCompile(`\b(?:60|240|420|780)\s*s\b`)

// TestBudgetIsStatedInExactlyOnePlace guards rmp #2585. The per-package cost
// budget must live in docs/test-layers.md and be REFERENCED elsewhere, never
// restated.
//
// This is not tidiness. The project instructions asserted "each package must
// stay under 60 s" while docs/test-layers.md described a 60 s soft budget, a
// 240 s hard ceiling and a per-package override — three different numbers for one
// quantity, in two files, neither of which named which of `make ci`'s two
// whole-suite passes it applied to. That distinction is worth a factor of 2.62:
// the suite measures 2586.6 s under -race and 988.7 s under the coverage pass, so
// the same tree is eleven-packages-over or one-package-over depending purely on
// which is meant.
//
// A second copy of a number is a second thing to keep true. This asserts there
// is only one.
func TestBudgetIsStatedInExactlyOnePlace(t *testing.T) {
	// Every document that is NOT the owner must refer, never restate. Three of
	// them stated the number independently, which is precisely how they came to
	// disagree.
	for _, f := range []struct{ path, link string }{
		{"CLAUDE.md", "docs/test-layers.md"},
		{"docs/test-battery.md", "test-layers.md"},
	} {
		body := readRepoFile(t, f.path)
		if m := budgetFigureRe.FindString(body); m != "" {
			t.Errorf("%s restates a per-package budget figure (%q). The budget belongs "+
				"in docs/test-layers.md alone; restating it is how these documents "+
				"drifted to different numbers (rmp #2585)", f.path, m)
		}
		if !strings.Contains(body, f.link) {
			t.Errorf("%s no longer references %s, so the budget is now stated in NO "+
				"place its reader is pointed at (rmp #2585)", f.path, f.link)
		}
	}

	// The owning document must actually carry the figures, or "stated in one
	// place" would be satisfied by stating it nowhere.
	layers := readRepoFile(t, "docs/test-layers.md")
	for _, want := range []string{"SOFT_BUDGET", "HARD_BUDGET", "PKG_HARD_BUDGET_OVERRIDES"} {
		if !strings.Contains(layers, want) {
			t.Errorf("docs/test-layers.md does not mention %q, so it is not actually "+
				"specifying the budget it is now the sole owner of", want)
		}
	}
}

// TestBudgetScriptReportsWithoutFailing guards rmp #3935: a package above its
// ceiling is reported and does not fail the run, while a stream without timings
// still does.
func TestBudgetScriptReportsWithoutFailing(t *testing.T) {
	testfw.Begin(t)
	script := filepath.Join(repoRoot(t), "scripts", "pkg_time_budget.sh")
	env := []string{"SOFT_BUDGET=60", "HARD_BUDGET=240", "PKG_HARD_BUDGET_OVERRIDES=/heavy=420"}
	run := func(want int, stream string) string {
		return runTool(t, env, want, "bash", "-c", `printf '%b' "$1" | bash "$2"`, "bash", stream, script)
	}

	out := run(0, `ok\tm/slow\t300.5s\nok\tm/heavy\t400.0s\nok\tm/quick\t1.0s\n`)
	_, over, found := strings.Cut(out, "exceed their hard per-package ceiling")
	if !found || !strings.Contains(over, "300.5s > 240s  m/slow") {
		t.Errorf("the package above its ceiling is not reported:\n%s", out)
	}
	if strings.Contains(over, "m/heavy") || strings.Contains(over, "m/quick") {
		t.Errorf("a package under its ceiling is reported as above it:\n%s", out)
	}

	run(2, `no timing here\n`)
}
