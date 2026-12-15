package value

// --- date bounds -------------------------------------------------------------
//
// The date column stores a Date as an int32 count of days since the Unix epoch
// (1970-01-01). A Date beyond the int32 range stays a boxed PropTemporal.

// parseCanonicalDate parses strictly "YYYY-MM-DD" (year may be more than four
// digits or negative-signed to match openCypher's extended-year dates). Returns
// ok=false on any deviation from the canonical form so non-date strings and
// non-canonical spellings never fold into the column.
func parseCanonicalDate(s string) (year, month, day int, ok bool) {
	// Split into year / month / day on the two ASCII hyphens, allowing a leading
	// sign on the year. We scan manually to avoid a strings/strconv import-heavy
	// path and to reject any non-canonical layout.
	i := 0
	neg := false
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		neg = s[i] == '-'
		i++
	}
	yStart := i
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == yStart || i >= len(s) || s[i] != '-' {
		return 0, 0, 0, false
	}
	year, ok = atoiRange(s[yStart:i])
	if !ok {
		return 0, 0, 0, false
	}
	if neg {
		year = -year
	}
	i++ // skip '-'
	// Month: exactly two digits.
	if i+2 > len(s) {
		return 0, 0, 0, false
	}
	month, ok = atoiRange(s[i : i+2])
	if !ok || month < 1 || month > 12 {
		return 0, 0, 0, false
	}
	i += 2
	if i >= len(s) || s[i] != '-' {
		return 0, 0, 0, false
	}
	i++ // skip '-'
	// Day: exactly two digits, and that must be the end of the string.
	if i+2 != len(s) {
		return 0, 0, 0, false
	}
	day, ok = atoiRange(s[i : i+2])
	if !ok || day < 1 || day > daysInMonth(year, month) {
		return 0, 0, 0, false
	}
	return year, month, day, true
}

// atoiRange parses a non-negative decimal integer from s (already known to be
// all digits by the caller for the fixed-width fields; the year field is
// validated here). Returns ok=false on overflow or a non-digit.
func atoiRange(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
		if n > 1<<30 { // generous bound; real years are tiny
			return 0, false
		}
	}
	return n, true
}

// daysInMonth returns the number of days in the given month of the given
// proleptic-Gregorian year.
func daysInMonth(year, month int) int {
	switch month {
	case 1, 3, 5, 7, 8, 10, 12:
		return 31
	case 4, 6, 9, 11:
		return 30
	case 2:
		if isLeap(year) {
			return 29
		}
		return 28
	}
	return 0
}

func isLeap(y int) bool {
	return (y%4 == 0 && y%100 != 0) || y%400 == 0
}

// daysFromCivil converts a proleptic-Gregorian date to a day count since the
// Unix epoch (1970-01-01 == 0). Uses Howard Hinnant's well-known algorithm,
// which is exact for the full int range. Returns an int64 to detect int32
// overflow at the call site.
func daysFromCivil(y, m, d int) int64 {
	yy := int64(y)
	if m <= 2 {
		yy--
	}
	era := yy
	if era < 0 {
		era -= 399
	}
	era /= 400
	yoe := yy - era*400
	mp := int64((m + 9) % 12)
	doy := (153*mp+2)/5 + int64(d) - 1
	doe := yoe*365 + yoe/4 - yoe/100 + doy
	return era*146097 + doe - 719468
}

// civilFromDays is the inverse of [daysFromCivil]: it converts a day count
// since the Unix epoch back to a proleptic-Gregorian (year, month, day).
func civilFromDays(z int64) (year, month, day int) {
	z += 719468
	era := z
	if era < 0 {
		era -= 146096
	}
	era /= 146097
	doe := z - era*146097
	yoe := (doe - doe/1460 + doe/36524 - doe/146096) / 365
	y := yoe + era*400
	doy := doe - (365*yoe + yoe/4 - yoe/100)
	mp := (5*doy + 2) / 153
	d := doy - (153*mp+2)/5 + 1
	m := mp + 3
	if mp >= 10 {
		m = mp - 9
	}
	if m <= 2 {
		y++
	}
	return int(y), int(m), int(d)
}
