package expr

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"regexp"
	"regexp/syntax"
	"runtime"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// alternation returns a pattern of n words of ten letters no two of which start alike.
func alternation(n int) string {
	words := make([]string, n)
	for i := range words {
		words[i] = fmt.Sprintf("%c%09d", rune('A'+i), i)
	}
	return strings.Join(words, "|")
}

// TestRegexSizeFollowsTheProgram compares the size of a pattern with the program that
// regexp compiles it to: it must not be much smaller, or the limit bounds nothing.
func TestRegexSizeFollowsTheProgram(t *testing.T) {
	testfw.Begin(t)
	for _, p := range []string{
		"", "a", "abcdefgh", "(?i)abcdefgh", "a|b", "(a|b)*", "(?:a*b?)", "[a-z]+x", "a{100}", "(a{10}){10}",
		"(?:ab|cd){3,7}", "(?:ab){5,}", "\\d+\\.\\d*", "(?s).*foo.*", strings.Repeat("(a|b)*", 200),
		strings.Repeat("(?:a*b?)", 500), strings.Join(strings.Fields(strings.Repeat("word ", 300)), "|"),
	} {
		tree, err := syntax.Parse(p, syntax.Perl)
		if err != nil {
			t.Fatal(err)
		}
		size := regexSize(tree, 1<<30)
		prog, err := syntax.Compile(tree.Simplify())
		if err != nil {
			t.Fatal(err)
		}
		if n := len(prog.Inst); n > 2*size+4 {
			t.Errorf("%.40q: size %d, but the program has %d instructions", p, size, n)
		}
	}
}

// TestRegexLimit pins which patterns are refused, that the error has its type, and that
// a refusal costs little memory. The first one took 512 MiB.
func TestRegexLimit(t *testing.T) {
	testfw.Begin(t)
	for name, tc := range map[string]struct {
		pattern string
		refused bool
	}{
		"groups":             {strings.Repeat("(a|b)*", 8000), true},
		"groups below":       {strings.Repeat("(a|b)*", 2000), false},
		"repetitions":        {strings.Repeat("(?:a{30}){30}", 30), true},
		"open repetitions":   {strings.Repeat("(?:abc){1000,}", 10), true},
		"repetitions below":  {strings.Repeat("(?:a{10}){100}", 10), false},
		"alternation":        {alternation(1500), false},
		"alternation of all": {alternation(4000), true},
		"classes":            {strings.Repeat("\\pL", 1000), true},
		"text":               {strings.Repeat("a", 1<<20), true},
		"brackets":           {strings.Repeat("(?:", 900) + "a" + strings.Repeat(")", 900), false},
	} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		re, size, err := compilePattern(nil, tc.pattern, DefaultMaxRegexSize)
		if err == nil {
			re.MatchString("ab")
		}
		runtime.ReadMemStats(&after)
		var ee *EvalError
		if errors.Is(err, ErrRegexTooLarge) != tc.refused || errors.As(err, &ee) != tc.refused || (err != nil) != tc.refused {
			t.Errorf("%s: size %d, %v, want refused %v", name, size, err, tc.refused)
		}
		used := int64(after.TotalAlloc - before.TotalAlloc)
		if used > 64<<20 {
			t.Errorf("%s: %d MiB", name, used>>20)
		}
		if err == nil && used > 1<<20 && used > regexSizeBytes*2*int64(max(size, len(tc.pattern))) {
			t.Errorf("%s: %d bytes for size %d: regexSizeBytes is too low", name, used, size)
		}
	}
}

// TestRegexCacheBoundsItsBytes pins that large patterns leave the cache before 1,024 of
// them are in it, and that one above the bound is still cached.
func TestRegexCacheBoundsItsBytes(t *testing.T) {
	testfw.Begin(t)
	c := newRegexCache(regexCacheCapacity)
	c.maxBytes = 1 << 20
	big := strings.Repeat("abcde", 500)
	for i := range 100 {
		if _, err := c.get(fmt.Sprint(big, i)); err != nil {
			t.Fatal(err)
		}
		if c.bytes > c.maxBytes {
			t.Fatalf("%d bytes after %d patterns, over %d", c.bytes, i+1, c.maxBytes)
		}
	}
	if n := c.len(); n < 2 || n > 10 {
		t.Errorf("%d patterns of 375 KB in 1 MiB", n)
	}
	huge := strings.Repeat("abcde", 2000)
	if _, err := c.get(huge); err != nil {
		t.Fatal(err)
	}
	if _, ok := c.entries[huge]; !ok || c.len() != 1 {
		t.Errorf("a pattern above the bound is not cached alone: %d entries", c.len())
	}
	if _, _, err := c.compile(nil, huge, 100); !errors.Is(err, ErrRegexTooLarge) {
		t.Errorf("a cached pattern above a lower limit: %v", err)
	}
}

// TestRegexMatchIsTheSame compares `=~` with regexp for random patterns and subjects, on
// each of the ways it matches: without the groups of a pattern that has many, and through
// the reader of a long match.
func TestRegexMatchIsTheSame(t *testing.T) {
	env := testfw.Begin(t)
	r := env.Rand()
	matched := 0
	for range testfw.AtLeast(r, 400) {
		pattern := randomPattern(r, 4)
		if r.IntN(2) == 0 {
			pattern += strings.Repeat("(x)?", regexMaxCaptures+1)
		}
		re, err := regexp.Compile(anchorRegexMatch(pattern))
		if err != nil {
			t.Fatalf("%q: %v", pattern, err)
		}
		got, size, err := compilePattern(nil, pattern, DefaultMaxRegexSize)
		if err != nil {
			t.Fatalf("%q: %v", pattern, err)
		}
		for range 10 {
			subject := randomSubject(r)
			want := re.MatchString(subject)
			if want {
				matched++
			}
			if got.MatchString(subject) != want {
				t.Errorf("%q =~ %q: want %v", subject, pattern, want)
			}
			reader := &regexReader{w: NewWork(context.Background()), text: subject, size: size}
			if got.MatchReader(reader) != want {
				t.Errorf("%q =~ %q through the reader: want %v", subject, pattern, want)
			}
		}
	}
	if matched < 100 {
		t.Errorf("only %d matches: the comparison proves nothing", matched)
	}
}

func randomPattern(r *rand.Rand, depth int) string {
	atoms := []string{"a", "b", "é", ".", "[ab]", "[^a]", "\\w", "\\b", "(?i)B", "(?s:.)", "^", "$", "", "\\n"}
	if depth == 0 {
		return testfw.Pick(r, atoms)
	}
	sub := func() string { return randomPattern(r, depth-1) }
	switch r.IntN(8) {
	case 0:
		return "(" + sub() + "|" + sub() + ")"
	case 1:
		return "(?:" + sub() + ")" + testfw.Pick(r, []string{"*", "+", "?", "*?", "{2}", "{1,3}", "{2,}"})
	case 2:
		return "(?P<n" + fmt.Sprint(r.IntN(1<<30)) + ">" + sub() + ")*"
	case 3:
		return testfw.Pick(r, atoms)
	default:
		return sub() + sub()
	}
}

func randomSubject(r *rand.Rand) string {
	var b strings.Builder
	for range r.IntN(8) {
		b.WriteString(testfw.Pick(r, []string{"a", "b", "B", "é", "\n", "x", "\xff", " "}))
	}
	return b.String()
}
