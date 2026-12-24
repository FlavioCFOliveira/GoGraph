package testfw

import (
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testlayers"
)

const modulePath = "github.com/FlavioCFOliveira/GoGraph"

func TestFNV64aMatchesStdlib(t *testing.T) {
	Begin(t)
	for _, s := range []string{"", "a", modulePath + "/internal/testfw/TestX", "TestX/sub#01"} {
		h := fnv.New64a()
		_, _ = h.Write([]byte(s)) // hash.Hash.Write never returns an error
		if got, want := fnv64a(s), h.Sum64(); got != want {
			t.Errorf("fnv64a(%q) = %016X, want %016X", s, got, want)
		}
	}
}

func TestFmix64(t *testing.T) {
	Begin(t)
	if fmix64(0) != 0 {
		t.Errorf("fmix64(0) = %016X, want 0 (MurmurHash3 finaliser fixes zero)", fmix64(0))
	}
	// Reference values of the MurmurHash3 fmix64 finaliser, computed step by
	// step from its definition.
	ref := func(k uint64) uint64 {
		k = (k ^ k>>33) * 0xff51afd7ed558ccd
		k = (k ^ k>>33) * 0xc4ceb93fe53b80cd
		return k ^ k>>33
	}
	seen := map[uint64]bool{}
	for i := range uint64(1000) {
		v := fmix64(i)
		if v != ref(i) {
			t.Fatalf("fmix64(%d) = %016X, want %016X", i, v, ref(i))
		}
		if seen[v] {
			t.Fatalf("fmix64 collision at %d", i)
		}
		seen[v] = true
	}
}

func TestTestSeedDependsOnNameAndImportPath(t *testing.T) {
	Begin(t)
	const master = 0xC0FFEE
	base := testSeed(master, modulePath+"/a", "TestX")
	tests := []struct {
		name, path, test string
		master           uint64
	}{
		{"different test name", modulePath + "/a", "TestY", master},
		{"different subtest name", modulePath + "/a", "TestX/sub", master},
		{"different import path", modulePath + "/b", "TestX", master},
		{"external test package", modulePath + "/a_test", "TestX", master},
		{"different master", modulePath + "/a", "TestX", master + 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := testSeed(tc.master, tc.path, tc.test); got == base {
				t.Errorf("testSeed(%X, %q, %q) = base seed %016X", tc.master, tc.path, tc.test, base)
			}
		})
	}
	if testSeed(master, modulePath+"/a", "TestX") != base {
		t.Error("testSeed is not deterministic")
	}
}

func TestImportPathFromFunc(t *testing.T) {
	Begin(t)
	tests := []struct{ fn, want string }{
		{modulePath + "/internal/testfw.TestX", modulePath + "/internal/testfw"},
		{modulePath + "/internal/testfw_test.TestX.func1", modulePath + "/internal/testfw_test"},
		{modulePath + "/internal/testfw_test.TestX.func1.2", modulePath + "/internal/testfw_test"},
		{"gopkg.in/yaml%2ev3.TestX", "gopkg.in/yaml%2ev3"},
		{"example.com/p.helper[go.shape.struct { a/b.C }]", "example.com/p"},
		{"main.TestX", "main"},
	}
	for _, tc := range tests {
		if got := importPathFromFunc(tc.fn); got != tc.want {
			t.Errorf("importPathFromFunc(%q) = %q, want %q", tc.fn, got, tc.want)
		}
	}
	if got := goTestTarget(modulePath + "/internal/testfw_test"); got != modulePath+"/internal/testfw" {
		t.Errorf("goTestTarget strips _test: got %q", got)
	}
	if got := goTestTarget("gopkg.in/yaml%2ev3"); got != "gopkg.in/yaml.v3" {
		t.Errorf("goTestTarget unescapes dots: got %q", got)
	}
}

func TestBeginInPackageImportPath(t *testing.T) {
	env := Begin(t)
	if want := modulePath + "/internal/testfw"; env.importPath != want {
		t.Fatalf("importPath = %q, want %q", env.importPath, want)
	}
	if !env.cfg.SubPinned && env.Seed() != testSeed(env.cfg.Master, env.importPath, t.Name()) {
		t.Errorf("Seed = %016X, want derived seed", env.Seed())
	}
}

func TestRunPatternAndShellQuote(t *testing.T) {
	Begin(t)
	tests := []struct{ name, want string }{
		{"TestInner", "^TestInner$"},
		{"TestX/iter=3", "^TestX$/^iter=3$"},
		{"TestX/a.b(c)+", `^TestX$/^a\.b\(c\)\+$`},
	}
	for _, tc := range tests {
		if got := runPattern(tc.name); got != tc.want {
			t.Errorf("runPattern(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got, want := shellQuote(`it's`), `'it'\''s'`; got != want {
		t.Errorf("shellQuote = %q, want %q", got, want)
	}
}

func TestSanitize(t *testing.T) {
	Begin(t)
	long := strings.Repeat("x", 100)
	tests := []struct{ in, want string }{
		{"TestX", "TestX"},
		{"TestX/sub case#01", "TestX_sub_case_01"},
		{"a.b-c_d", "a.b-c_d"},
		{"é/*?", "_____"}, // é is two bytes
		{long, long[:64]},
	}
	for _, tc := range tests {
		if got := sanitize(tc.in); got != tc.want {
			t.Errorf("sanitize(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRarelyPercent(t *testing.T) {
	Begin(t)
	tests := []struct {
		layer LayerKind
		m     int
		want  int
	}{
		{Short, 1, 1},
		{Soak, 1, 1},
		{Soak, 2, 1},  // 1 + int(1*ln 2) = 1
		{Short, 3, 2}, // 1 + int(ln 3) = 2
		{Nightly, 1, 5},
		{Nightly, 4, 11}, // 5 + int(5*ln 4) = 11
		{Nightly, 1000, 20},
	}
	for _, tc := range tests {
		if got := rarelyPercent(tc.layer, tc.m); got != tc.want {
			t.Errorf("rarelyPercent(%d, %d) = %d, want %d", tc.layer, tc.m, got, tc.want)
		}
	}
}

func TestIntBetween(t *testing.T) {
	env := Begin(t)
	r := env.Rand()
	tests := []struct{ lo, hi int }{{0, 0}, {-3, 3}, {5, 6}, {math.MinInt, math.MaxInt}, {math.MinInt, 0}}
	for _, tc := range tests {
		for range 200 {
			if v := IntBetween(r, tc.lo, tc.hi); v < tc.lo || v > tc.hi {
				t.Fatalf("IntBetween(%d, %d) = %d", tc.lo, tc.hi, v)
			}
		}
	}
	seen := map[int]bool{}
	for range 1000 {
		seen[IntBetween(r, -3, 3)] = true
	}
	if len(seen) != 7 {
		t.Errorf("IntBetween(-3, 3) produced %d distinct values in 1000 draws, want 7", len(seen))
	}
	s := []int{1, 2, 3}
	if v := Pick(r, s); v < 1 || v > 3 {
		t.Errorf("Pick = %d", v)
	}
	Shuffle(r, s)
	if s[0]+s[1]+s[2] != 6 {
		t.Errorf("Shuffle lost elements: %v", s)
	}
}

// clearConfigEnv unsets every framework variable for the test (empty means
// unset to parseConfig).
func clearConfigEnv(t *testing.T) {
	t.Helper()
	for _, v := range []string{envSeed, envMultiplier, envIters, envVerbose, envMaxFailures,
		envLeaveTemp, envPin, envAwaitsFix, envMonster, soakEnvVar, nightlyEnvVar} {
		t.Setenv(v, "")
	}
}

func TestParseConfig(t *testing.T) {
	Begin(t)
	tests := []struct {
		name    string
		env     map[string]string
		wantErr string // variable named in the error; "" means success
		check   func(*Config) bool
	}{
		{"seed master only", map[string]string{envSeed: "ABC"}, "", func(c *Config) bool {
			return c.Master == 0xABC && c.MasterFromEnv && !c.SubPinned
		}},
		{"seed pinned", map[string]string{envSeed: "AB:CD"}, "", func(c *Config) bool {
			return c.Master == 0xAB && c.SubPinned && c.Sub == 0xCD
		}},
		{"seed lower case", map[string]string{envSeed: "abc"}, "", func(c *Config) bool { return c.Master == 0xABC }},
		{"seed unset is random", nil, "", func(c *Config) bool { return !c.MasterFromEnv }},
		{"defaults", nil, "", func(c *Config) bool {
			return c.Multiplier == 1 && c.Iters == 1 && !c.Verbose && c.MaxFailures == 0 && !c.LeaveTemp && !c.AwaitsFix && !c.Monster && c.Pin == ""
		}},
		{"soak default multiplier", map[string]string{soakEnvVar: "1"}, "", func(c *Config) bool { return c.Multiplier == 2 }},
		{"nightly default multiplier", map[string]string{nightlyEnvVar: "1"}, "", func(c *Config) bool { return c.Multiplier == 4 }},
		{"all knobs", map[string]string{envMultiplier: "3", envIters: "5", envVerbose: "1", envMaxFailures: "2",
			envLeaveTemp: "1", envPin: "page=4096", envAwaitsFix: "1", envMonster: "1"}, "", func(c *Config) bool {
			return c.Multiplier == 3 && c.Iters == 5 && c.Verbose && c.MaxFailures == 2 && c.LeaveTemp &&
				c.Pin == "page=4096" && c.AwaitsFix && c.Monster
		}},
		{"seed not hex", map[string]string{envSeed: "zz"}, envSeed, nil},
		{"seed 0x prefix", map[string]string{envSeed: "0xAB"}, envSeed, nil},
		{"seed empty sub", map[string]string{envSeed: "AB:"}, envSeed, nil},
		{"seed too long", map[string]string{envSeed: "12345678901234567"}, envSeed, nil},
		{"multiplier zero", map[string]string{envMultiplier: "0"}, envMultiplier, nil},
		{"iters not int", map[string]string{envIters: "x"}, envIters, nil},
		{"iters zero", map[string]string{envIters: "0"}, envIters, nil},
		{"verbose two", map[string]string{envVerbose: "2"}, envVerbose, nil},
		{"maxfailures negative", map[string]string{envMaxFailures: "-1"}, envMaxFailures, nil},
		{"leave temp yes", map[string]string{envLeaveTemp: "yes"}, envLeaveTemp, nil},
		{"awaitsfix true", map[string]string{envAwaitsFix: "true"}, envAwaitsFix, nil},
		{"monster x", map[string]string{envMonster: "x"}, envMonster, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			c, err := parseConfig()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("parseConfig() error = %v, want one naming %s", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseConfig(): %v", err)
			}
			if testlayers.IsSoak && strings.Contains(tc.name, "default") {
				t.Skip("build-tag layer fixes the default multiplier; row covers the untagged build")
			}
			if !tc.check(c) {
				t.Errorf("parseConfig() = %+v", *c)
			}
		})
	}
	// strconv errors are wrapped, so callers can inspect them.
	clearConfigEnv(t)
	t.Setenv(envIters, "x")
	if _, err := parseConfig(); !errors.Is(err, strconv.ErrSyntax) {
		t.Errorf("parseConfig() error %v does not wrap strconv.ErrSyntax", err)
	}
}

// skipRecorder is the sliver of testing.TB the testlayers gates and the
// framework gates use, recording whether they skipped.
type skipRecorder struct {
	testing.TB
	skipped bool
	msg     string
}

func (f *skipRecorder) Helper() {}

func (f *skipRecorder) Skipf(format string, args ...any) {
	f.skipped = true
	f.msg = fmt.Sprintf(format, args...)
}

func TestLayerMatchesTestlayers(t *testing.T) {
	Begin(t)
	values := []string{"", "1", "0", "true"}
	for _, soak := range values {
		for _, nightly := range values {
			t.Run("SOAK_FULL="+soak+",GOGRAPH_NIGHTLY="+nightly, func(t *testing.T) {
				t.Setenv(soakEnvVar, soak)
				t.Setenv(nightlyEnvVar, nightly)
				s, n := &skipRecorder{TB: t}, &skipRecorder{TB: t}
				testlayers.RequireSoak(s)
				testlayers.RequireNightly(n)
				want := Short
				switch {
				case !n.skipped:
					want = Nightly
				case !s.skipped:
					want = Soak
				}
				if got := Layer(); got != want {
					t.Errorf("Layer() = %d, want %d (testlayers: soak admitted=%v, nightly admitted=%v)", got, want, !s.skipped, !n.skipped)
				}
			})
		}
	}
}

func TestReproTarget(t *testing.T) {
	Begin(t)
	caller := modulePath + "/internal/testfw/conform/indexconf"
	tests := []struct{ main, caller, want string }{
		{modulePath + "/graph/index/relprop.test", caller, modulePath + "/graph/index/relprop"},
		{modulePath + "/internal/testfw.test", modulePath + "/internal/testfw_test", modulePath + "/internal/testfw"},
		{"gopkg.in/yaml.v3.test", "gopkg.in/yaml%2ev3_test", "gopkg.in/yaml.v3"},
		{"command-line-arguments.test", caller + "_test", caller},
		{".test", caller, caller},
		{"", caller, caller},
		{modulePath + "/cmd/gograph-bench", caller, caller},
	}
	for _, tc := range tests {
		if got := reproTarget(tc.main, tc.caller); got != tc.want {
			t.Errorf("reproTarget(%q, %q) = %q, want %q", tc.main, tc.caller, got, tc.want)
		}
	}
	if got, want := mainPath(), modulePath+"/internal/testfw.test"; got != want {
		t.Errorf("mainPath() = %q, want %q", got, want)
	}
}

// TestSeedDerivationUnchanged pins the seed derivation to values computed
// with the code before task #3722, which changed only the package printed on
// the reproduce line: every existing test keeps its seed.
func TestSeedDerivationUnchanged(t *testing.T) {
	Begin(t)
	tests := []struct {
		master     uint64
		path, name string
		want       uint64
	}{
		{0xABC, modulePath + "/internal/testfw", "TestInner", 0x7E5E9C3636920964},
		{0xABC, modulePath + "/internal/testfw/conform/indexconf", "TestConformance/kind2/build-log", 0x19231984F0363F6A},
		{0x0123456789ABCDEF, modulePath + "/internal/testfw_test", "TestSeedDependsOnImportPath", 0xD43A68CBF9FBE47E},
		{0, modulePath + "/graph/index/relprop_test", "TestConformance", 0x5240AD19FEE3679B},
	}
	for _, tc := range tests {
		if got := testSeed(tc.master, tc.path, tc.name); got != tc.want {
			t.Errorf("testSeed(%X, %q, %q) = %016X, want %016X", tc.master, tc.path, tc.name, got, tc.want)
		}
	}
	if got, want := iterSeed(0xDEADBEEF, 3), uint64(0x4BCC0244F0A14F99); got != want {
		t.Errorf("iterSeed(DEADBEEF, 3) = %016X, want %016X", got, want)
	}
}
