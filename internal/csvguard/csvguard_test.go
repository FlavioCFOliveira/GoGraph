package csvguard_test

import (
	"encoding/csv"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/FlavioCFOliveira/GoGraph/internal/csvguard"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

func TestMain(m *testing.M) { testfw.Main(m) }

func TestReader(t *testing.T) {
	testfw.Begin(t)
	for name, c := range map[string]struct {
		text string
		bad  bool
	}{
		"LF":                       {"a,b\n1,2\n", false},
		"CR LF":                    {"a,b\r\n1,2\r\n", false},
		"CR":                       {"a,b\r1,2\r", true},
		"CR after a comment":       {"# x\ra,b\r1,2\r", true},
		"mixed":                    {"a,b\n1,2\r3,4\n", true},
		"CR CR LF":                 {"a,b\r\r\n", true},
		"CR at the end":            {"a,b\n1,2\r", false},
		"CR in quotes":             {"a,\"b\rc\"\n1,2\n", false},
		"CR after a quoted field":  {"a,\"b\"\r1,2\n", true},
		"two quotes, CR in quotes": {"\"a\"\"\r\"\n", false},
		"quote in a comment":       {"# say \"hi\n# \"\n1,2\r3,4\n", true},
		"comment with one quote":   {"# \"\na,b\r\n", false},
		"empty":                    {"", false},
	} {
		for _, r := range []io.Reader{strings.NewReader(c.text), iotest.OneByteReader(strings.NewReader(c.text))} {
			_, err := io.ReadAll(csvguard.New(r, ',', '#', csvguard.Limits{}))
			if errors.Is(err, csvguard.ErrBareCR) != c.bad || !c.bad && err != nil {
				t.Errorf("%s: %v, want refused %t", name, err, c.bad)
			}
		}
	}
	if _, err := io.ReadAll(csvguard.New(strings.NewReader("a\nb\nc\rd"), ',', 0, csvguard.Limits{})); err == nil || !strings.Contains(err.Error(), "line 3:") {
		t.Errorf("%v, want the line of the CR, 3", err)
	}
}

// TestReaderAgreesWithTheParser: over random texts that encoding/csv accepts, the guard
// refuses exactly those with a bare CR that is not the content of a quoted field, and
// passes the bytes of the others on unchanged.
func TestReaderAgreesWithTheParser(t *testing.T) {
	r := testfw.Begin(t).Rand()
	refused, passed := 0, 0
	for range 200_000 {
		delim := []rune{',', 'é'}[r.IntN(2)]
		comment := []rune{0, '#', 'ê'}[r.IntN(3)] // ê shares its first byte with é
		parts := []string{"a", "\r", "\n", "\r\n", `"`, `"`, `""`, string(delim), string(delim), "#", "ê"}
		var b strings.Builder
		for range 1 + r.IntN(14) {
			b.WriteString(parts[r.IntN(len(parts))])
		}
		text := b.String()

		p := csv.NewReader(strings.NewReader(text))
		p.Comma, p.Comment, p.FieldsPerRecord = delim, comment, -1
		recs, err := p.ReadAll()
		if err != nil {
			continue // not CSV: the parser reports it
		}
		bare := strings.Count(strings.ReplaceAll(strings.TrimSuffix(text, "\r"), "\r\n", ""), "\r")
		lines := strings.SplitAfter(text, "\n")
		q := csv.NewReader(strings.NewReader(text))
		q.Comma, q.Comment, q.FieldsPerRecord = delim, comment, -1
		for range recs {
			rec, err := q.Read()
			if err != nil {
				t.Fatal(err)
			}
			for i, field := range rec {
				if l, col := q.FieldPos(i); strings.HasPrefix(lines[l-1][col-1:], `"`) {
					bare -= strings.Count(field, "\r") // content
				}
			}
		}
		out, err := io.ReadAll(csvguard.New(iotest.HalfReader(strings.NewReader(text)), delim, comment, csvguard.Limits{}))
		if errors.Is(err, csvguard.ErrBareCR) != (bare > 0) {
			t.Fatalf("%q, delimiter %q, comment %q: %v, but %d bare CR outside quotes", text, delim, comment, err, bare)
		}
		if err == nil && string(out) != text {
			t.Fatalf("%q: passed on as %q", text, out)
		}
		if err != nil {
			refused++
		} else {
			passed++
		}
	}
	if refused < 1000 || passed < 1000 {
		t.Errorf("%d texts refused and %d passed: the test proves little", refused, passed)
	}
}
