package csvguard_test

import (
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/FlavioCFOliveira/GoGraph/internal/csvguard"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestReader_Limits: a record at the limit passes, one byte or field more is refused with
// the line, whatever the size of the reads (rmp #4030).
func TestReader_Limits(t *testing.T) {
	testfw.Begin(t)
	limits := csvguard.Limits{RecordBytes: 10, Fields: 4}
	for name, c := range map[string]struct {
		text string
		want error
		line int
	}{
		"size at the limit":           {"0123456789\n0123456789\n", nil, 0},
		"size at the limit, CR LF":    {"012345678\r\n0,1\r\n", nil, 0},
		"size at the limit, no LF":    {"a\n0123456789", nil, 0},
		"size over the limit":         {"a\nb\n01234567890\n", csvguard.ErrRecordTooLarge, 3},
		"many short records":          {strings.Repeat("a,b,c\n", 9000), nil, 0},
		"quoted at the limit":         {"\"01\n34567\"\n", nil, 0},
		"quote that does not end":     {"a,b\nc,\"d\ne\nf\ng\nh\n", csvguard.ErrRecordTooLarge, 2},
		"record begins before quote":  {"\"a\nb\",\"c\ndefghi\"\n", csvguard.ErrRecordTooLarge, 2},
		"quote ended before the rest": {"\"a\nb\",cdefghij\n", csvguard.ErrRecordTooLarge, 1},
		"fields at the limit":         {",,,\n,,,\n", nil, 0},
		"fields over the limit":       {"a\n,,,,\n", csvguard.ErrTooManyFields, 2},
		"delimiters in quotes":        {"\",,,,,\"\n", nil, 0},
		"long comment":                {"# 0123456789\n", csvguard.ErrRecordTooLarge, 1},
	} {
		for size, reads := range map[string]func(io.Reader) io.Reader{
			"whole": func(r io.Reader) io.Reader { return r }, "bytes": iotest.OneByteReader,
		} {
			for _, comment := range []rune{0, '#'} { // without comments whole chunks are skipped
				_, err := io.ReadAll(csvguard.New(reads(strings.NewReader(c.text)), ',', comment, limits))
				if !errors.Is(err, c.want) || c.want != nil && !strings.HasPrefix(err.Error(), fmt.Sprintf("line %d: ", c.line)) {
					t.Errorf("%s, %s, comment %q: %v, want %v on line %d", name, size, comment, err, c.want, c.line)
				}
			}
		}
	}
}

// TestReader_LimitsAgreeWithRecords compares the verdict on random texts, read in chunks
// of any size, with the records that encoding/csv finds in them.
func TestReader_LimitsAgreeWithRecords(t *testing.T) {
	r := testfw.Begin(t).Rand()
	refused, passed := 0, 0
	for range testfw.AtLeast(r, 4000) {
		var text strings.Builder
		var bytes, fields int // of the largest record
		for range r.IntN(6) {
			row := make([]string, 1+r.IntN(6))
			for i := range row {
				row[i] = strings.Repeat("x\n,\""[r.IntN(4):][:1], r.IntN(5))
			}
			var one strings.Builder
			w := csv.NewWriter(&one)
			if err := w.Write(row); err != nil {
				t.Fatal(err)
			}
			w.Flush()
			text.WriteString(one.String())
			bytes, fields = max(bytes, one.Len()-1), max(fields, len(row))
		}
		limits := csvguard.Limits{RecordBytes: 1 + r.Int64N(30), Fields: 1 + r.IntN(6)}
		tooBig, tooMany := int64(bytes) > limits.RecordBytes, fields > limits.Fields
		_, err := io.ReadAll(csvguard.New(&chunks{r: r, s: text.String()}, ',', 0, limits))
		if (err != nil) != (tooBig || tooMany) || errors.Is(err, csvguard.ErrRecordTooLarge) && !tooBig || errors.Is(err, csvguard.ErrTooManyFields) && !tooMany {
			t.Fatalf("%q with %+v: %v, but the largest record has %d bytes and %d fields", text.String(), limits, err, bytes, fields)
		}
		if err != nil {
			refused++
		} else {
			passed++
		}
	}
	if refused == 0 || passed == 0 {
		t.Fatalf("%d refused, %d passed: the test compares nothing", refused, passed)
	}
}

// chunks reads s in pieces of random size.
type chunks struct {
	r *rand.Rand
	s string
}

func (c *chunks) Read(p []byte) (int, error) {
	if c.s == "" {
		return 0, io.EOF
	}
	n := copy(p, c.s[:1+c.r.IntN(len(c.s))])
	c.s = c.s[n:]
	return n, nil
}

func BenchmarkReader(b *testing.B) {
	text := strings.Repeat("n12345,Some Name,42,2020-01-01\n", 1<<15)
	b.SetBytes(int64(len(text)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := io.Copy(io.Discard, struct{ io.Reader }{csvguard.New(strings.NewReader(text), ',', 0, csvguard.Limits{RecordBytes: csvguard.DefaultRecordBytes, Fields: 1 << 18})}); err != nil {
			b.Fatal(err)
		}
	}
}
