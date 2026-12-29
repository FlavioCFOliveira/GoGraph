package csv_test

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FlavioCFOliveira/GoGraph/graph/io/csv"
	"github.com/FlavioCFOliveira/GoGraph/internal/testfw"
)

// TestRecordLimit_4030: a quoted field that does not end was held in memory up to
// MaxBytes, at four times its size. Every reader refuses it at MaxRecordBytes.
func TestRecordLimit_4030(t *testing.T) {
	testfw.Begin(t)
	open := "a,b,1\nc,\"d\n" + strings.Repeat("x\n", 2000)
	whole := "a,b,1\nc," + strings.Repeat("d", 3000) + ",2\n"
	big := "a," + strings.Repeat("b", int(csv.DefaultMaxRecordBytes)) + "\n"
	for name, read := range map[string]func(text string, o csv.Options) error{
		"ReadInto": func(text string, o csv.Options) error {
			_, _, err := csv.ReadInto(strings.NewReader(text), o)
			return err
		},
		"BuildStore": func(text string, o csv.Options) error {
			_, err := csv.BuildStore(t.Context(), strings.NewReader(text), filepath.Join(t.TempDir(), "store"), o)
			return err
		},
	} {
		for _, c := range []struct {
			name, text string
			limit      int64
			want       error
		}{
			{"open quote", open, 3500, csv.ErrRecordTooLarge},
			{"long field", whole, 2999, csv.ErrRecordTooLarge},
			{"long field below the limit", whole, 3500, nil},
			{"default", big, 0, csv.ErrRecordTooLarge},
			{"no limit", big, -1, nil},
		} {
			o := csv.DefaultOptions()
			o.MaxRecordBytes = c.limit
			err := read(c.text, o)
			if !errors.Is(err, c.want) {
				t.Errorf("%s, %s: %v, want %v", name, c.name, err, c.want)
			}
			if c.name == "open quote" && err != nil && !strings.Contains(err.Error(), "line 2:") {
				t.Errorf("%s: %q does not name the line of the quote", name, err)
			}
		}
	}
}
