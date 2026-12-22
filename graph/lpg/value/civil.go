package value

// --- date bounds -------------------------------------------------------------
//
// The date column stores a Date as an int32 count of days since the Unix epoch
// (1970-01-01). A Date beyond the int32 range stays a boxed PropTemporal.

// parseCanonicalDate parses strictly "YYYY-MM-DD" (year may be more than four
// digits or negative-signed to match openCypher's extended-year dates). Returns
// ok=false on any deviation from the canonical form so non-date strings and
// non-canonical spellings never fold into the column. The year may be any
// int64; the caller converts it with [daysFromCivilChecked], which refuses a
// date beyond the int64 day count.
func parseCanonicalDate(s string) (year int64, month, day int, ok bool) {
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
	year, ok = atoiYear(s[yStart:i])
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

// atoiYear parses the all-digit year field s as a non-negative int64. Returns
// ok=false on overflow; s is non-empty and all digits (parseCanonicalDate
// scanned it).
func atoiYear(s string) (int64, bool) {
	const maxYear = 1<<63 - 1
	var n int64
	for i := 0; i < len(s); i++ {
		d := int64(s[i] - '0')
		if n > (maxYear-d)/10 {
			return 0, false
		}
		n = n*10 + d
	}
	return n, true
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
func daysInMonth(year int64, month int) int {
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

func isLeap(y int64) bool {
	return (y%4 == 0 && y%100 != 0) || y%400 == 0
}

// Gregorian cycle constants: 400 years hold exactly 146097 days, and
// 0000-03-01 (the start of Hinnant's shifted year) is 719468 days before the
// Unix epoch.
const (
	daysPer400Years = 146097
	epochShiftDays  = 719468
)

// floorDiv returns the floor of a/b for b > 0.
func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b < 0 {
		q--
	}
	return q
}

// daysFromCivil converts a proleptic-Gregorian date to a day count since the
// Unix epoch (1970-01-01 == 0), by Howard Hinnant's algorithm. Its arithmetic
// wraps, so the result is exact whenever the true day count fits an int64;
// [daysFromCivilChecked] detects the dates for which it does not.
func daysFromCivil(y int64, m, d int) int64 {
	yy := y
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
	return era*daysPer400Years + doe - epochShiftDays
}

// daysFromCivilChecked is [daysFromCivil] for an untrusted date: ok is false
// when the day count of y-m-d does not fit an int64. The check converts the
// result back: civil dates and day counts correspond one to one, so a wrapped
// count never converts back to the same date.
func daysFromCivilChecked(y int64, m, d int) (int64, bool) {
	days := daysFromCivil(y, m, d)
	by, bm, bd := civilFromDays(days)
	return days, by == y && bm == m && bd == d
}

// civilFromDays is the inverse of [daysFromCivil]: it converts a day count
// since the Unix epoch back to a proleptic-Gregorian (year, month, day). It is
// exact for every int64 day count: the count is split by the 400-year cycle
// before Hinnant's epoch shift is added, so no step overflows (|year| stays
// below 2.6e16).
func civilFromDays(z int64) (year int64, month, day int) {
	era := floorDiv(z, daysPer400Years)
	doe := z - era*daysPer400Years + epochShiftDays // in [719468, 865564]
	era += doe / daysPer400Years
	doe %= daysPer400Years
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
	return y, int(m), int(d)
}

// epochSeconds returns days*86400 + sod for sod in [0, 86400), and false when
// the sum does not fit an int64. The arithmetic wraps; a wrapped sum differs
// from the true one by a multiple of 2^64, so its day is not days.
func epochSeconds(days, sod int64) (int64, bool) {
	s := days*86400 + sod
	return s, floorDiv(s, 86400) == days
}

// splitEpochSeconds splits s into its day since the epoch and its second of
// that day, in [0, 86400).
func splitEpochSeconds(s int64) (days, sod int64) {
	days = floorDiv(s, 86400)
	return days, s - days*86400
}
