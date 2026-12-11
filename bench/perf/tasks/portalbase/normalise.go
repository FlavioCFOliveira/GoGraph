package portalbase

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// The normalisation rules of docs/benchmarks/portalbase-dataset.md § 3. Each
// mirrors the reference script (/Volumes/DataAUX/datasets/portalbase/scripts/
// volumes.py) so the graph reproduces the measured volumes.

// nifNorm returns the canonical NIF of a raw identifier (§ 3.2): strip, remove
// whitespace and dots; a result of exactly nine decimal digits is the NIF.
// "" or "-" (the placeholder) and anything else give "".
func nifNorm(raw string) string {
	s := pyStrip(raw)
	if s == "" || s == "-" {
		return ""
	}
	var b strings.Builder
	n := 0
	for _, r := range s {
		if r == '.' || isPySpace(r) {
			continue
		}
		if !isPyDigit(r) {
			return ""
		}
		n++
		if n > 9 {
			return ""
		}
		b.WriteRune(r)
	}
	if n != 9 {
		return ""
	}
	return b.String()
}

// parseISODate parses YYYY-MM-DD into days since 1970-01-01; ok is false for
// "" and an error is returned for any other form.
func parseISODate(s string) (days int64, ok bool, err error) {
	if s == "" {
		return 0, false, nil
	}
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return 0, false, fmt.Errorf("%w: date %q", ErrSource, s)
	}
	return t.Unix() / 86400, true, nil
}

// parsePTDateTime parses the modification form dd/mm/yyyy 00:00:00 (§ 2):
// the time must be midnight, so no information is dropped.
func parsePTDateTime(s string) (days int64, ok bool, err error) {
	if s == "" {
		return 0, false, nil
	}
	d, rest, found := strings.Cut(s, " ")
	if !found || rest != "00:00:00" {
		return 0, false, fmt.Errorf("%w: date-time %q is not at midnight", ErrSource, s)
	}
	t, err := time.Parse("02/01/2006", d)
	if err != nil {
		return 0, false, fmt.Errorf("%w: date-time %q", ErrSource, s)
	}
	return t.Unix() / 86400, true, nil
}

// excelEpochDays is 1899-12-30, day 0 of the Excel 1900 date system as every
// modern writer uses it, in days since 1970-01-01.
const excelEpochDays = -25569

// excelDate converts an Excel serial (days, optionally with a time fraction)
// to days since 1970-01-01, keeping the calendar date.
func excelDate(s string) (int64, error) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 1 || f > 2958465 {
		return 0, fmt.Errorf("%w: Excel date serial %q", ErrSource, s)
	}
	return int64(math.Floor(f)) + excelEpochDays, nil
}

// isDecimalText reports whether s is an optionally signed decimal with
// optional fraction ("116631.59", "-3", "0.5"): the numeric form of the
// announcement PrecoBase (§ 3.5).
func isDecimalText(s string) bool {
	if s != "" && (s[0] == '-' || s[0] == '+') {
		s = s[1:]
	}
	ip, fp, dot := strings.Cut(s, ".")
	if ip == "" || (dot && fp == "") {
		return false
	}
	for _, part := range []string{ip, fp} {
		for i := 0; i < len(part); i++ {
			if part[i] < '0' || part[i] > '9' {
				return false
			}
		}
	}
	return true
}

// splitBidder splits a concorrentes entry "<NIF>-<name>" on its first '-'
// (§ 3.3); "--<name>" is the placeholder NIF "-". ok is false when the entry
// has no '-'.
func splitBidder(s string) (nif, name string, ok bool) {
	i := strings.IndexByte(s, '-')
	if i < 0 {
		return "", "", false
	}
	nif, name = pyStrip(s[:i]), pyStrip(s[i+1:])
	if nif == "" && strings.HasPrefix(name, "-") {
		nif, name = "-", pyStrip(name[1:])
	}
	return nif, name, true
}

// splitCPVString splits an announcement CPV entry "<NNNNNNNN-D> - <description>".
func splitCPVString(s string) (id, desc string, ok bool) {
	if len(s) < 14 || s[10:13] != " - " || !isCPVID(s[:10]) {
		return "", "", false
	}
	return s[:10], s[13:], true
}

// isCPVID reports whether s is a CPV id "NNNNNNNN-D".
func isCPVID(s string) bool {
	if len(s) != 10 || s[8] != '-' {
		return false
	}
	for i := 0; i < 10; i++ {
		if i != 8 && (s[i] < '0' || s[i] > '9') {
			return false
		}
	}
	return true
}

// splitNUTS splits a NUTs entry "<code> - <name>": the code is two capital
// letters then up to three digits or capitals.
func splitNUTS(s string) (code, name string, ok bool) {
	c, n, found := strings.Cut(s, " - ")
	if !found || n == "" || len(c) < 2 || len(c) > 5 || strings.ContainsAny(n, "\n\r") {
		return "", "", false
	}
	for i := 0; i < len(c); i++ {
		ch := c[i]
		upper := ch >= 'A' && ch <= 'Z'
		if i < 2 && !upper || i >= 2 && !upper && (ch < '0' || ch > '9') {
			return "", "", false
		}
	}
	return c, n, true
}

// cpvParent returns the parent of an 8-digit CPV code (§ 3.5): the code with
// its last significant digit zeroed; "" for a division (two significant
// digits or fewer).
func cpvParent(code string) string {
	s := strings.TrimRight(code, "0")
	if len(s) <= 2 {
		return ""
	}
	return s[:len(s)-1] + strings.Repeat("0", 8-len(s)+1)
}

// cpvLevel returns the number of significant digits of a CPV code.
func cpvLevel(code string) int64 {
	return int64(len(strings.TrimRight(code, "0")))
}

// splitLocation splits a localExecucao entry on ',' into at most three
// stripped parts (country, district, municipality).
func splitLocation(s string) ([]string, error) {
	parts := strings.Split(s, ",")
	if len(parts) > 3 {
		return nil, fmt.Errorf("%w: location %q has more than three parts", ErrSource, s)
	}
	for i := range parts {
		parts[i] = pyStrip(parts[i])
	}
	return parts, nil
}

// canonicalDecimal returns the shortest decimal of at most six places that
// equals x up to float noise (a relative 1e-12), or x itself: the xlsx
// writes doubles with 17 significant digits, so 5367.744 reads as
// 5367.7439999999997.
func canonicalDecimal(x float64) float64 {
	tol := math.Abs(x)*1e-12 + 1e-12
	for d := 0; d <= 6; d++ {
		r, err := strconv.ParseFloat(strconv.FormatFloat(x, 'f', d, 64), 64)
		if err == nil && math.Abs(r-x) <= tol {
			return r
		}
	}
	return x
}
