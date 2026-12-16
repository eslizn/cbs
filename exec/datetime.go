package exec

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/eslizn/cbs/engine/format"
)

// This file is a faithful port of SQLite's date.c (the date/time SQL
// functions): time-value parsing, Julian-day arithmetic, modifiers and
// strftime substitutions.

// sqliteDateTime mirrors SQLite's DateTime struct. iJD is the Julian day
// number times 86400000.
type sqliteDateTime struct {
	iJD       int64 // julian day number × 86400000
	Y, M, D   int   // year, month, day
	h, m      int   // hour, minutes
	tz        int   // timezone offset in minutes
	s         float64
	validJD   bool
	validYMD  bool
	validHMS  bool
	nFloor    int  // days to implement "floor"
	rawS      bool // raw numeric value stored in s
	isError   bool
	useSubsec bool
	isUtc     bool
	isLocal   bool
}

// maxJD is the Julian day number (×86400000) for 9999-12-31 23:59:59.999.
const maxJD = int64(464269060799999)

func daysInMonth(year, month int) int {
	switch month {
	case 2:
		if year%4 == 0 && (year%100 != 0 || year%400 == 0) {
			return 29
		}
		return 28
	case 4, 6, 9, 11:
		return 30
	default:
		return 31
	}
}

func (p *sqliteDateTime) validJulianDay() bool {
	return p.iJD >= 0 && p.iJD <= maxJD
}

// getDigits converts up to 3 fields from zDate per the SQLite format
// spec. Returns the number of conversions and the remaining offset.
func getDigits3(zDate string, format string) ([]int, string, bool) {
	// aMx: a=12 b=14 c=24 d=31 e=59 f=14712 (year up to 4 digits)
	aMx := []int{12, 14, 24, 31, 59, 14712}
	vals := make([]int, 0, 3)
	pos := 0
	for i := 0; i < len(format); i += 4 {
		if i+3 > len(format) {
			break
		}
		n := int(format[i] - '0')
		min := int(format[i+1] - '0')
		max := aMx[format[i+2]-'a']
		nextC := byte(0)
		if i+3 < len(format) {
			nextC = format[i+3]
		}
		val := 0
		for k := 0; k < n; k++ {
			if pos >= len(zDate) || zDate[pos] < '0' || zDate[pos] > '9' {
				return vals, zDate, len(vals) == 3
			}
			val = val*10 + int(zDate[pos]-'0')
			pos++
		}
		if val < min || val > max || (nextC != 0 && (pos >= len(zDate) || nextC != zDate[pos])) {
			return vals, zDate, false
		}
		vals = append(vals, val)
		if nextC != 0 {
			pos++
		}
	}
	if pos > len(zDate) {
		pos = len(zDate)
	}
	return vals, zDate[pos:], true
}

// parseTimezone parses a timezone suffix (+/-HH:MM or Z) at the end of a
// date-time string. Returns the new offset and remaining string, or ok=false.
func parseTimezone(zDate string, p *sqliteDateTime) (string, bool) {
	for len(zDate) > 0 && (zDate[0] == ' ' || zDate[0] == '\t') {
		zDate = zDate[1:]
	}
	p.tz = 0
	c := byte(0)
	if len(zDate) > 0 {
		c = zDate[0]
	}
	var sgn int
	if c == '-' {
		sgn = -1
	} else if c == '+' {
		sgn = 1
	} else if c == 'Z' || c == 'z' {
		zDate = zDate[1:]
		p.isLocal = false
		p.isUtc = true
	} else {
		return zDate, c == 0
	}
	if c != 'Z' && c != 'z' {
		zDate = zDate[1:]
		vals, rest, ok := getDigits3(zDate, "20b:20e")
		if !ok || len(vals) != 2 {
			return zDate, false
		}
		nHr, nMn := vals[0], vals[1]
		zDate = rest
		p.tz = sgn * (nMn + nHr*60)
		if p.tz == 0 {
			p.isLocal = false
			p.isUtc = true
		}
	}
	for len(zDate) > 0 && (zDate[0] == ' ' || zDate[0] == '\t') {
		zDate = zDate[1:]
	}
	return zDate, len(zDate) == 0
}

// parseHhMmSs parses HH:MM[:SS[.FFF]] with an optional timezone.
func parseHhMmSs(zDate string, p *sqliteDateTime) bool {
	vals, rest, ok := getDigits3(zDate, "20c:20e")
	if !ok || len(vals) != 2 {
		return false
	}
	h, m := vals[0], vals[1]
	zDate = rest
	s := 0
	ms := 0.0
	if len(zDate) > 0 && zDate[0] == ':' {
		zDate = zDate[1:]
		vals, rest, ok := getDigits3(zDate, "20e")
		if !ok || len(vals) != 1 {
			return false
		}
		s = vals[0]
		zDate = rest
		if len(zDate) > 0 && zDate[0] == '.' && len(zDate) > 1 && zDate[1] >= '0' && zDate[1] <= '9' {
			zDate = zDate[1:]
			rScale := 1.0
			for len(zDate) > 0 && zDate[0] >= '0' && zDate[0] <= '9' {
				ms = ms*10.0 + float64(zDate[0]-'0')
				rScale *= 10.0
				zDate = zDate[1:]
			}
			ms /= rScale
			if ms > 0.999 {
				ms = 0.999
			}
		}
	}
	p.validJD = false
	p.rawS = false
	p.validHMS = true
	p.h = h
	p.m = m
	p.s = float64(s) + ms
	rest2, ok := parseTimezone(zDate, p)
	if !ok {
		return false
	}
	_ = rest2
	return true
}

// computeJD converts YMD+HMS to the Julian day number.
func (p *sqliteDateTime) computeJD() {
	if p.validJD {
		return
	}
	Y, M, D := p.Y, p.M, p.D
	if !p.validYMD {
		Y, M, D = 2000, 1, 1
	}
	if Y < -4713 || Y > 9999 || p.rawS {
		p.datetimeError()
		return
	}
	if M <= 2 {
		Y--
		M += 12
	}
	A := (Y + 4800) / 100
	B := 38 - A + (A / 4)
	X1 := 36525 * (Y + 4716) / 100
	X2 := 306001 * (M + 1) / 10000
	p.iJD = int64((float64(X1+X2+D+B) - 1524.5) * 86400000)
	p.validJD = true
	if p.validHMS {
		p.iJD += int64(p.h)*3600000 + int64(p.m)*60000 + int64(p.s*1000+0.5)
		if p.tz != 0 {
			p.iJD -= int64(p.tz) * 60000
			p.validYMD = false
			p.validHMS = false
			p.tz = 0
			p.isUtc = true
			p.isLocal = false
		}
	}
}

// daysOfMonth returns the number of days in month m (1..12) of year y.
func daysOfMonth(y, m int) int {
	if (1<<uint(m))&0x15aa != 0 {
		return 31
	}
	if m != 2 {
		return 30
	}
	if y%4 == 0 && (y%100 != 0 || y%400 == 0) {
		return 29
	}
	return 28
}

// computeFloor sets nFloor per SQLite's day-of-month overflow rules.
func (p *sqliteDateTime) computeFloor() {
	if p.D <= 28 {
		p.nFloor = 0
	} else if (1<<p.M)&0x15aa != 0 {
		p.nFloor = 0
	} else if p.M != 2 {
		if p.D == 31 {
			p.nFloor = 1
		}
	} else if p.Y%4 != 0 || (p.Y%100 == 0 && p.Y%400 != 0) {
		p.nFloor = p.D - 28
	} else {
		p.nFloor = p.D - 29
	}
}

func (p *sqliteDateTime) datetimeError() {
	*p = sqliteDateTime{}
	p.isError = true
}

// parseYyyyMmDd parses YYYY-MM-DD[ HH:MM:SS...].
func parseYyyyMmDd(zDate string, p *sqliteDateTime) bool {
	neg := false
	if len(zDate) > 0 && zDate[0] == '-' {
		zDate = zDate[1:]
		neg = true
	}
	vals, rest, ok := getDigits3(zDate, "40f-21a-21d")
	if !ok || len(vals) != 3 {
		return false
	}
	Y, M, D := vals[0], vals[1], vals[2]
	zDate = rest
	for len(zDate) > 0 && (zDate[0] == ' ' || zDate[0] == '\t' || zDate[0] == 'T') {
		zDate = zDate[1:]
	}
	if parseHhMmSs(zDate, p) {
		// got the time
	} else if len(zDate) == 0 {
		p.validHMS = false
	} else {
		return false
	}
	p.validJD = false
	p.validYMD = true
	p.Y = Y
	if neg {
		p.Y = -Y
	}
	p.M = M
	p.D = D
	p.computeFloor()
	if p.tz != 0 {
		p.computeJD()
	}
	return true
}

// setRawDateNumber stores a numeric time value.
func (p *sqliteDateTime) setRawDateNumber(r float64) {
	p.s = r
	p.rawS = true
	if r >= 0.0 && r < 5373484.5 {
		p.iJD = int64(r*86400000.0 + 0.5)
		p.validJD = true
	}
}

// parseDateOrTime attempts to parse the input string.
func parseDateOrTime(zDate string, p *sqliteDateTime) bool {
	if parseYyyyMmDd(zDate, p) {
		return false
	}
	if parseHhMmSs(zDate, p) {
		return false
	}
	lower := strings.ToLower(zDate)
	if lower == "now" {
		return false // caller fills current time
	}
	// sqlite3AtoF must consume the ENTIRE (whitespace-trimmed) string;
	// a bare numeric prefix is not a time value.
	if r, ok := parseFloatFull(zDate); ok {
		p.setRawDateNumber(r)
		return false
	}
	if lower == "subsec" || lower == "subsecond" {
		p.useSubsec = true
		return false
	}
	return true
}

// parseFloatFull parses a float only when the entire (whitespace-trimmed)
// string is numeric, matching parseDateOrTime's sqlite3AtoF>0 test.
func parseFloatFull(s string) (float64, bool) {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0, false
	}
	// A trailing non-numeric character disqualifies the string.
	if !allNumeric(t) {
		return 0, false
	}
	f, err := strconv.ParseFloat(t, 64)
	if err != nil {
		return 0, false
	}
	return f, true
}

// allNumeric reports whether the string is a valid SQLite number (sign,
// digits, optional fraction and exponent).
func allNumeric(s string) bool {
	if s == "" {
		return false
	}
	i := 0
	if s[i] == '+' || s[i] == '-' {
		i++
	}
	digits := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
		digits++
	}
	if i < len(s) && s[i] == '.' {
		i++
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
			digits++
		}
	}
	if digits == 0 {
		return false
	}
	if i < len(s) && (s[i] == 'e' || s[i] == 'E') {
		i++
		if i < len(s) && (s[i] == '+' || s[i] == '-') {
			i++
		}
		expDigits := 0
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
			expDigits++
		}
		if expDigits == 0 {
			return false
		}
	}
	return i == len(s)
}

// parseFloatPrefix parses a leading float (SQLite's sqlite3AtoF semantics).
func parseFloatPrefix(s string) (float64, bool) {
	t := strings.TrimSpace(s)
	if t == "" {
		return 0, false
	}
	// Must start with digit, '.', '+' or '-'.
	c := t[0]
	if !(c >= '0' && c <= '9') && c != '.' && c != '+' && c != '-' {
		return 0, false
	}
	end := 0
	if c == '+' || c == '-' {
		end = 1
	}
	digits := 0
	startDigits := end
	for end < len(t) && t[end] >= '0' && t[end] <= '9' {
		end++
		digits++
	}
	if end < len(t) && t[end] == '.' {
		end++
		for end < len(t) && t[end] >= '0' && t[end] <= '9' {
			end++
			digits++
		}
	}
	if digits == 0 {
		return 0, false
	}
	if end < len(t) && (t[end] == 'e' || t[end] == 'E') {
		k := end + 1
		if k < len(t) && (t[k] == '+' || t[k] == '-') {
			k++
		}
		if k < len(t) && t[k] >= '0' && t[k] <= '9' {
			end = k
			for end < len(t) && t[end] >= '0' && t[end] <= '9' {
				end++
			}
		}
	}
	_ = startDigits
	f, err := strconv.ParseFloat(t[:end], 64)
	if err != nil {
		return 0, false
	}
	return f, true
}

// autoAdjustDate interprets a raw number as a Julian day or unix time.
func (p *sqliteDateTime) autoAdjustDate() {
	if !p.rawS || p.validJD {
		p.rawS = false
	} else if p.s >= -210866760000.0 && p.s <= 253402300799.0 {
		r := p.s*1000.0 + 210866760000000.0
		p.validYMD = false
		p.validHMS = false
		p.tz = 0
		p.iJD = int64(r + 0.5)
		p.validJD = true
		p.rawS = false
	}
}

// computeYMD computes year/month/day from the Julian day.
func (p *sqliteDateTime) computeYMD() {
	if p.validYMD {
		return
	}
	if !p.validJD {
		p.Y, p.M, p.D = 2000, 1, 1
	} else if !p.validJulianDay() {
		p.datetimeError()
		return
	} else {
		Z := int((p.iJD + 43200000) / 86400000)
		alpha := int((float64(Z)+32044.75)/36524.25) - 52
		A := Z + 1 + alpha - ((alpha + 100) / 4) + 25
		B := A + 1524
		C := int((float64(B) - 122.1) / 365.25)
		D := (36525 * (C & 32767)) / 100
		E := int((float64(B) - float64(D)) / 30.6001)
		X1 := int(30.6001 * float64(E))
		p.D = B - D - X1
		if E < 14 {
			p.M = E - 1
		} else {
			p.M = E - 13
		}
		if p.M > 2 {
			p.Y = C - 4716
		} else {
			p.Y = C - 4715
		}
	}
	p.validYMD = true
}

// computeHMS computes hour/minute/seconds from the Julian day.
func (p *sqliteDateTime) computeHMS() {
	if p.validHMS {
		return
	}
	p.computeJD()
	dayMs := int((p.iJD + 43200000) % 86400000)
	p.s = float64(dayMs%60000) / 1000.0
	dayMin := dayMs / 60000
	p.m = dayMin % 60
	p.h = dayMin / 60
	p.rawS = false
	p.validHMS = true
}

// clearYMDHMS clears the cached YMD/HMS and timezone.
func (p *sqliteDateTime) clearYMDHMS() {
	p.validYMD = false
	p.validHMS = false
	p.tz = 0
}

// toLocaltime shifts a UTC time to the local timezone, mirroring SQLite's
// toLocaltime(): computeJD() first, then read the local wall-clock fields
// and mark validYMD/validHMS so the wall clock is used for output.
func (p *sqliteDateTime) toLocaltime() {
	p.computeJD()
	if !p.validJD || p.isError {
		return
	}
	// Convert iJD (ms since -4713-11-24 12:00:00) to a unix time using
	// separate seconds/milliseconds to avoid int64 overflow for
	// dates far from 1970 (unixMs can reach ~2.1e14 ms).
	unixMs := p.iJD - 210866760000000
	sec := unixMs / 1000
	ms := unixMs - sec*1000
	if ms < 0 {
		sec--
		ms += 1000
	}
	t := time.Unix(sec, ms*int64(time.Millisecond)).In(time.Local)
	p.Y = t.Year()
	p.M = int(t.Month())
	p.D = t.Day()
	p.h = t.Hour()
	p.m = t.Minute()
	p.s = float64(t.Second()) + float64(ms)/1000.0
	p.validYMD = true
	p.validHMS = true
	p.validJD = false
	p.rawS = false
	p.tz = 0
	p.isError = false
	p.isUtc = false
	p.isLocal = true
}

// parseModifier applies one modifier; returns ok.
func (p *sqliteDateTime) parseModifier(z string, idx int) bool {
	if len(z) == 0 {
		return false
	}
	lower := strings.ToLower(z)
	switch lower[0] {
	case 'a':
		if lower == "auto" {
			if idx > 1 {
				return false
			}
			p.autoAdjustDate()
			return true
		}
	case 'c':
		if lower == "ceiling" {
			p.computeJD()
			p.clearYMDHMS()
			p.nFloor = 0
			return true
		}
	case 'e':
		if !strings.HasPrefix(lower, "end of ") {
			return false
		}
		if !p.validJD && !p.validYMD && !p.validHMS {
			return false
		}
		what := lower[7:]
		p.computeYMD()
		p.validHMS = true
		p.h = 23
		p.m = 59
		p.s = 59.999
		p.rawS = false
		p.tz = 0
		p.validJD = false
		switch what {
		case "month":
			p.D = daysOfMonth(p.Y, p.M)
			p.nFloor = 0
			return true
		case "year":
			p.M = 12
			p.D = 31
			p.nFloor = 0
			return true
		case "day":
			return true
		}
		return false
	case 'f':
		if lower == "floor" {
			p.computeJD()
			p.iJD -= int64(p.nFloor) * 86400000
			p.nFloor = 0
			p.clearYMDHMS()
			return true
		}
	case 'j':
		if lower == "julianday" {
			if idx > 1 {
				return false
			}
			if p.validJD && p.rawS {
				p.rawS = false
				return true
			}
			return false
		}
	case 'l':
		if lower == "localtime" {
			if !p.isLocal {
				p.toLocaltime()
			}
			p.isUtc = false
			p.isLocal = true
			return true
		}
	case 'u':
		if lower == "unixepoch" && p.rawS {
			if idx > 1 {
				return false
			}
			r := p.s*1000.0 + 210866760000000.0
			if r >= 0.0 && r < 464269060800000.0 {
				p.clearYMDHMS()
				p.iJD = int64(r + 0.5)
				p.validJD = true
				p.rawS = false
				return true
			}
			return false
		}
		if lower == "utc" {
			if !p.isUtc {
				// SQLite's iterative guess: find the UTC instant whose
				// localtime equals the current wall clock.
				p.computeJD()
				if !p.validJD || p.isError {
					return false
				}
				iOrigJD := p.iJD
				iGuess := iOrigJD
				var iErr int64
				cnt := 0
				for {
					iGuess -= iErr
					var g sqliteDateTime
					g.iJD = iGuess
					g.validJD = true
					g.toLocaltime()
					g.computeJD()
					iErr = g.iJD - iOrigJD
					if iErr == 0 {
						break
					}
					cnt++
					if cnt >= 3 {
						break
					}
				}
				*p = sqliteDateTime{}
				p.iJD = iGuess
				p.validJD = true
				p.isUtc = true
				p.isLocal = false
			}
			return true
		}
	case 'w':
		if strings.HasPrefix(lower, "weekday ") {
			arg := z[8:]
			if r, ok := parseFloatFull(arg); ok && r >= -6.0 && r <= 6.0 && r == float64(int(r)) {
				n := int(r)
				if n < 0 {
					n = -n
				}
				p.computeYMD()
				p.computeHMS()
				p.tz = 0
				p.validJD = false
				p.computeJD()
				Z := ((p.iJD + 129600000) / 86400000) % 7
				if Z != int64(n) {
					if Z > int64(n) {
						Z -= 7
					}
					p.iJD += (int64(n) - Z) * 86400000
					if strings.ContainsRune(arg, '-') {
						p.iJD -= 7 * 86400000
					}
				}
				p.clearYMDHMS()
				p.nFloor = 0
				return true
			}
		}
	case 's':
		if !strings.HasPrefix(lower, "start of ") {
			if lower == "subsec" || lower == "subsecond" {
				p.useSubsec = true
				return true
			}
			return false
		}
		if !p.validJD && !p.validYMD && !p.validHMS {
			return false
		}
		what := strings.ToLower(z[9:])
		p.computeYMD()
		p.validHMS = true
		p.h = 0
		p.m = 0
		p.s = 0.0
		p.rawS = false
		p.tz = 0
		p.validJD = false
		switch what {
		case "month":
			p.D = 1
			return true
		case "year":
			p.M = 1
			p.D = 1
			return true
		case "day":
			return true
		}
		return false
	case '+', '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		return p.parseNumericModifier(z)
	}
	return false
}

// parseNumericModifier handles NNN days/hours/minutes/seconds/months/years,
// +/-YYYY-MM-DD and +/-HH:MM:SS forms.
func (p *sqliteDateTime) parseNumericModifier(z string) bool {
	z0 := z[0]
	// Find the numeric prefix (stop at ':', whitespace, or '-' after 5-6 digits).
	n := 1
	for n < len(z) {
		if z[n] == ':' {
			break
		}
		if z[n] == ' ' || z[n] == '\t' {
			break
		}
		if z[n] == '-' {
			if n == 5 && len(z) > 6 && isDigitsN(z[1:], 4) {
				break
			}
			if n == 6 && len(z) > 7 && isDigitsN(z[1:], 5) {
				break
			}
		}
		n++
	}
	r, ok := parseFloatPrefix(z[:n])
	if !ok {
		return false
	}
	z2 := z
	if n < len(z) && z[n] == '-' {
		// +/-YYYY-MM-DD
		if z0 != '+' && z0 != '-' {
			return false
		}
		body := z[1:]
		if n == 5 {
			vals, rest, ok := getDigits3(body, "40f-20a-20d")
			if !ok || len(vals) != 3 {
				return false
			}
			Y, M, D := vals[0], vals[1], vals[2]
			z2 = rest
			if M >= 12 || D >= 31 {
				return false
			}
			p.computeYMD()
			p.computeHMS()
			p.validJD = false
			if z0 == '-' {
				p.Y -= Y
				p.M -= M
				D = -D
			} else {
				p.Y += Y
				p.M += M
			}
			x := 0
			if p.M > 0 {
				x = (p.M - 1) / 12
			} else {
				x = (p.M - 12) / 12
			}
			p.Y += x
			p.M -= x * 12
			p.computeFloor()
			p.computeJD()
			p.validHMS = false
			p.validYMD = false
			p.iJD += int64(D) * 86400000
			if len(z2) == 0 {
				return true
			}
			if (z2[0] == ' ' || z2[0] == '\t') && len(z2) > 1 {
				vals, _, ok := getDigits3(z2[1:], "20c:20e")
				if ok && len(vals) == 2 {
					// Point at the time part (HH:MM:SS...); n is the
					// position of the ':' after HH, matching the pure
					// +/-HH:MM:SS modifier handling below.
					z2 = z2[1:]
					n = 2
					goto hms
				}
			}
			return false
		}
		return false
	}
hms:
	if n < len(z2) && z2[n] == ':' {
		// +/-HH:MM:SS.FFF: the body starts after the sign (the ':' at
		// z2[n] is the separator, and z2[0] is the sign).
		body := z2
		if len(body) > 0 && body[0] >= '0' && body[0] <= '9' {
			// bare number
		} else {
			body = body[1:]
		}
		var tx sqliteDateTime
		if !parseHhMmSs(body, &tx) {
			return false
		}
		tx.computeJD()
		tx.iJD -= 43200000
		day := tx.iJD / 86400000
		tx.iJD -= day * 86400000
		if z0 == '-' {
			tx.iJD = -tx.iJD
		}
		p.computeJD()
		p.clearYMDHMS()
		p.iJD += tx.iJD
		return true
	}
	// +NNN days/hours/minutes/seconds/months/years
	z = z[n:]
	for len(z) > 0 && (z[0] == ' ' || z[0] == '\t') {
		z = z[1:]
	}
	unit := strings.ToLower(z)
	if len(unit) < 3 || len(unit) > 10 {
		return false
	}
	if unit[len(unit)-1] == 's' {
		unit = unit[:len(unit)-1]
	}
	p.computeJD()
	rRounder := -0.5
	if r >= 0 {
		rRounder = 0.5
	}
	p.nFloor = 0
	type xform struct {
		name    string
		rLimit  float64
		rXform  float64
		isMonth bool
		isYear  bool
	}
	xforms := []xform{
		{"second", 4.6427e+14, 1.0, false, false},
		{"minute", 7.7379e+12, 60.0, false, false},
		{"hour", 1.2897e+11, 3600.0, false, false},
		{"day", 5373485.0, 86400.0, false, false},
		{"month", 176546.0, 2592000.0, true, false},
		{"year", 14713.0, 31536000.0, false, true},
	}
	for _, xf := range xforms {
		if xf.name == unit && r > -xf.rLimit && r < xf.rLimit {
			switch {
			case xf.isMonth:
				p.computeYMD()
				p.computeHMS()
				p.M += int(r)
				x := 0
				if p.M > 0 {
					x = (p.M - 1) / 12
				} else {
					x = (p.M - 12) / 12
				}
				p.Y += x
				p.M -= x * 12
				p.computeFloor()
				p.validJD = false
				r -= float64(int(r))
			case xf.isYear:
				p.computeYMD()
				p.computeHMS()
				p.Y += int(r)
				p.computeFloor()
				p.validJD = false
				r -= float64(int(r))
			}
			p.computeJD()
			p.iJD += int64(r*1000.0*xf.rXform + rRounder)
			p.clearYMDHMS()
			return true
		}
	}
	return false
}

func isDigitsN(s string, n int) bool {
	if len(s) < n {
		return false
	}
	for i := 0; i < n; i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// isDate parses the arguments into a DateTime; returns ok.
// currentTime supplies the "now" value as a unix-milliseconds iJD.
func isDate(args []format.Value, currentTime time.Time, p *sqliteDateTime) bool {
	*p = sqliteDateTime{}
	if len(args) == 0 {
		p.iJD = unixMsToJD(currentTime.UnixNano() / int64(time.Millisecond))
		p.validJD = true
		p.isUtc = true
		return true
	}
	first := args[0]
	if first.Kind == format.ValueFloat || first.Kind == format.ValueInt {
		var r float64
		if first.Kind == format.ValueInt {
			r = float64(first.Int)
		} else {
			r = first.Float
		}
		p.setRawDateNumber(r)
	} else {
		if first.Kind == format.ValueNull {
			return false
		}
		z := valueToText(first)
		// "now" needs the current time.
		if strings.ToLower(strings.TrimSpace(z)) == "now" {
			p.iJD = unixMsToJD(currentTime.UnixNano() / int64(time.Millisecond))
			p.validJD = true
			p.isUtc = true
			p.isLocal = false
		} else if parseDateOrTime(z, p) {
			return false
		}
	}
	for i := 1; i < len(args); i++ {
		if args[i].Kind == format.ValueNull {
			return false
		}
		if !p.parseModifier(valueToText(args[i]), i) {
			return false
		}
	}
	p.computeJD()
	if p.isError || !p.validJulianDay() {
		return false
	}
	if len(args) == 1 && p.validYMD && p.D > 28 {
		// Normalize YYYY-MM-DD overflow (2023-02-31 → 2023-03-03).
		p.validYMD = false
	}
	return true
}

// unixMsToJD converts unix milliseconds to the internal JD representation.
func unixMsToJD(ms int64) int64 {
	return ms + 210866760000000
}

// sqliteDateFunc implements date/time output functions.
func sqliteDateFunc(kind string, args []format.Value, now time.Time) (format.Value, error) {
	var x sqliteDateTime
	if !isDate(args, now, &x) {
		return format.Value{Kind: format.ValueNull}, nil
	}
	switch kind {
	case "julianday":
		x.computeJD()
		return format.Value{Kind: format.ValueFloat, Float: float64(x.iJD) / 86400000.0}, nil
	case "unixepoch":
		x.computeJD()
		if x.useSubsec {
			return format.Value{Kind: format.ValueFloat, Float: float64(x.iJD-210866760000000) / 1000.0}, nil
		}
		return format.Value{Kind: format.ValueInt, Int: x.iJD/1000 - 210866760000}, nil
	case "datetime":
		x.computeYMD()
		x.computeHMS()
		Y := x.Y
		if Y < 0 {
			Y = -Y
		}
		var sb strings.Builder
		if x.Y < 0 {
			sb.WriteByte('-')
		}
		write4(&sb, Y)
		sb.WriteByte('-')
		write2(&sb, x.M)
		sb.WriteByte('-')
		write2(&sb, x.D)
		sb.WriteByte(' ')
		write2(&sb, x.h)
		sb.WriteByte(':')
		write2(&sb, x.m)
		sb.WriteByte(':')
		if x.useSubsec {
			s := int(1000.0*x.s + 0.5)
			write2(&sb, s/1000)
			sb.WriteByte('.')
			write3(&sb, s%1000)
		} else {
			write2(&sb, int(x.s))
		}
		return format.Value{Kind: format.ValueText, Bytes: []byte(sb.String())}, nil
	case "time":
		x.computeHMS()
		var sb strings.Builder
		write2(&sb, x.h)
		sb.WriteByte(':')
		write2(&sb, x.m)
		sb.WriteByte(':')
		if x.useSubsec {
			s := int(1000.0*x.s + 0.5)
			write2(&sb, s/1000)
			sb.WriteByte('.')
			write3(&sb, s%1000)
		} else {
			write2(&sb, int(x.s))
		}
		return format.Value{Kind: format.ValueText, Bytes: []byte(sb.String())}, nil
	case "date":
		x.computeYMD()
		Y := x.Y
		if Y < 0 {
			Y = -Y
		}
		var sb strings.Builder
		if x.Y < 0 {
			sb.WriteByte('-')
		}
		write4(&sb, Y)
		sb.WriteByte('-')
		write2(&sb, x.M)
		sb.WriteByte('-')
		write2(&sb, x.D)
		return format.Value{Kind: format.ValueText, Bytes: []byte(sb.String())}, nil
	}
	return format.Value{Kind: format.ValueNull}, nil
}

// sqliteTimeDiff implements SQLite's calendar-aware timediff(A, B) result.
// The returned span is suitable as a modifier: datetime(B, timediff(A, B))
// reconstructs A for valid date/time values.
func sqliteTimeDiff(args []format.Value, now time.Time) (format.Value, error) {
	if len(args) != 2 {
		return format.Value{Kind: format.ValueNull}, nil
	}
	var from, to sqliteDateTime
	if !isDate([]format.Value{args[0]}, now, &from) || !isDate([]format.Value{args[1]}, now, &to) {
		return format.Value{Kind: format.ValueNull}, nil
	}
	from.computeYMD()
	from.computeHMS()
	to.computeYMD()
	to.computeHMS()

	sign := byte('+')
	var years, months int
	if from.iJD >= to.iJD {
		years = from.Y - to.Y
		if years != 0 {
			to.Y = from.Y
			to.validYMD = true
			to.validJD = false
			to.computeJD()
		}
		months = from.M - to.M
		if months < 0 {
			years--
			months += 12
		}
		if months != 0 {
			to.M = from.M
			to.validYMD = true
			to.validJD = false
			to.computeJD()
		}
		for from.iJD < to.iJD {
			months--
			if months < 0 {
				months = 11
				years--
			}
			to.M--
			if to.M < 1 {
				to.M = 12
				to.Y--
			}
			to.validYMD = true
			to.validJD = false
			to.computeJD()
		}
	} else {
		sign = '-'
		years = to.Y - from.Y
		if years != 0 {
			to.Y = from.Y
			to.validYMD = true
			to.validJD = false
			to.computeJD()
		}
		months = to.M - from.M
		if months < 0 {
			years--
			months += 12
		}
		if months != 0 {
			to.M = from.M
			to.validYMD = true
			to.validJD = false
			to.computeJD()
		}
		for from.iJD > to.iJD {
			months--
			if months < 0 {
				months = 11
				years--
			}
			to.M++
			if to.M > 12 {
				to.M = 1
				to.Y++
			}
			to.validYMD = true
			to.validJD = false
			to.computeJD()
		}
	}
	deltaJD := from.iJD - to.iJD
	if sign == '-' {
		deltaJD = -deltaJD
	}
	delta := sqliteDateTime{iJD: deltaJD + 148699540800000, validJD: true}
	delta.computeYMD()
	delta.computeHMS()
	var sb strings.Builder
	sb.WriteByte(sign)
	write4(&sb, years)
	sb.WriteByte('-')
	write2(&sb, months)
	sb.WriteByte('-')
	write2(&sb, delta.D-1)
	sb.WriteByte(' ')
	write2(&sb, delta.h)
	sb.WriteByte(':')
	write2(&sb, delta.m)
	sb.WriteByte(':')
	write2(&sb, int(delta.s))
	sb.WriteByte('.')
	write3(&sb, int(delta.s*1000+0.5)%1000)
	return format.Value{Kind: format.ValueText, Bytes: []byte(sb.String())}, nil
}

// year4 renders a year with SQLite 3.55.0 appendYear semantics: at least
// four digits, preceded by "-" when negative ("0001", "-0001", "1234").
func year4(y int) string {
	if y < 0 {
		ay := -y
		if ay > 9999 {
			return "-" + strconv.Itoa(ay)
		}
		return "-" + pad4(ay)
	}
	if y > 9999 {
		return strconv.Itoa(y)
	}
	return pad4(y)
}

func pad4(v int) string {
	return string([]byte{
		byte('0' + (v/1000)%10),
		byte('0' + (v/100)%10),
		byte('0' + (v/10)%10),
		byte('0' + v%10),
	})
}

func write2(sb *strings.Builder, v int) {
	sb.WriteByte(byte('0' + (v/10)%10))
	sb.WriteByte(byte('0' + v%10))
}

func write3(sb *strings.Builder, v int) {
	sb.WriteByte(byte('0' + (v/100)%10))
	sb.WriteByte(byte('0' + (v/10)%10))
	sb.WriteByte(byte('0' + v%10))
}

func write4(sb *strings.Builder, v int) {
	sb.WriteByte(byte('0' + (v/1000)%10))
	sb.WriteByte(byte('0' + (v/100)%10))
	sb.WriteByte(byte('0' + (v/10)%10))
	sb.WriteByte(byte('0' + v%10))
}

// daysAfterJan01 returns the zero-based day number within the year.
func daysAfterJan01(p *sqliteDateTime) int {
	jan01 := *p
	jan01.validJD = false
	jan01.M = 1
	jan01.D = 1
	jan01.computeJD()
	return int((p.iJD - jan01.iJD + 43200000) / 86400000)
}

// daysAfterMonday: 0=Monday .. 6=Sunday.
func daysAfterMonday(p *sqliteDateTime) int {
	return int((p.iJD+43200000)/86400000) % 7
}

// daysAfterSunday: 0=Sunday .. 6=Saturday.
func daysAfterSunday(p *sqliteDateTime) int {
	return int((p.iJD+129600000)/86400000) % 7
}

// sqliteStrftime implements strftime(FORMAT, ...).
func sqliteStrftime(args []format.Value, now time.Time) (format.Value, error) {
	if len(args) == 0 {
		return format.Value{Kind: format.ValueNull}, nil
	}
	if args[0].Kind == format.ValueNull {
		return format.Value{Kind: format.ValueNull}, nil
	}
	zFmt := valueToText(args[0])
	var x sqliteDateTime
	if !isDate(args[1:], now, &x) {
		return format.Value{Kind: format.ValueNull}, nil
	}
	x.computeJD()
	x.computeYMD()
	x.computeHMS()
	var sb strings.Builder
	for i := 0; i < len(zFmt); i++ {
		if zFmt[i] != '%' {
			sb.WriteByte(zFmt[i])
			continue
		}
		i++
		if i >= len(zFmt) {
			break
		}
		cf := zFmt[i]
		switch cf {
		case 'd':
			write2(&sb, x.D)
		case 'e':
			if x.D < 10 {
				sb.WriteByte(' ')
			}
			sb.WriteString(strconv.Itoa(x.D))
		case 'f':
			// SQLite renders %f as "%06.3f" (SS.SSS with a leading zero).
			s := x.s
			if s > 59.999 {
				s = 59.999
			}
			sb.WriteString(fmt.Sprintf("%06.3f", s))
		case 'F':
			sb.WriteString(year4(x.Y))
			sb.WriteByte('-')
			write2(&sb, x.M)
			sb.WriteByte('-')
			write2(&sb, x.D)
		case 'G', 'g':
			y := x
			y.iJD += int64(3-daysAfterMonday(&x)) * 86400000
			y.validYMD = false
			y.computeYMD()
			if cf == 'g' {
				ay := y.Y
				if ay < 0 {
					ay = -ay
				}
				write2(&sb, ay%100)
			} else {
				sb.WriteString(year4(y.Y))
			}
		case 'H':
			write2(&sb, x.h)
		case 'k':
			if x.h < 10 {
				sb.WriteByte(' ')
			}
			sb.WriteString(strconv.Itoa(x.h))
		case 'I', 'l':
			h := x.h
			if h > 12 {
				h -= 12
			}
			if h == 0 {
				h = 12
			}
			if cf == 'I' {
				write2(&sb, h)
			} else {
				if h < 10 {
					sb.WriteByte(' ')
				}
				sb.WriteString(strconv.Itoa(h))
			}
		case 'j':
			v := daysAfterJan01(&x) + 1
			sb.WriteByte(byte('0' + (v/100)%10))
			sb.WriteByte(byte('0' + (v/10)%10))
			sb.WriteByte(byte('0' + v%10))
		case 'J':
			sb.WriteString(strconv.FormatFloat(float64(x.iJD)/86400000.0, 'g', 16, 64))
		case 'm':
			write2(&sb, x.M)
		case 'M':
			write2(&sb, x.m)
		case 'p', 'P':
			if x.h >= 12 {
				if cf == 'p' {
					sb.WriteString("PM")
				} else {
					sb.WriteString("pm")
				}
			} else {
				if cf == 'p' {
					sb.WriteString("AM")
				} else {
					sb.WriteString("am")
				}
			}
		case 'R':
			write2(&sb, x.h)
			sb.WriteByte(':')
			write2(&sb, x.m)
		case 's':
			if x.useSubsec {
				v := (float64(x.iJD) - 210866760000000.0) / 1000.0
				sb.WriteString(strconv.FormatFloat(v, 'f', 3, 64))
			} else {
				iS := x.iJD/1000 - 210866760000
				sb.WriteString(strconv.FormatInt(iS, 10))
			}
		case 'S':
			write2(&sb, int(x.s))
		case 'T':
			write2(&sb, x.h)
			sb.WriteByte(':')
			write2(&sb, x.m)
			sb.WriteByte(':')
			write2(&sb, int(x.s))
		case 'u', 'w':
			c := byte(daysAfterSunday(&x) + '0')
			if c == '0' && cf == 'u' {
				c = '7'
			}
			sb.WriteByte(c)
		case 'U':
			v := (daysAfterJan01(&x) - daysAfterSunday(&x) + 7) / 7
			write2(&sb, v)
		case 'V':
			y := x
			y.iJD += int64(3-daysAfterMonday(&x)) * 86400000
			y.validYMD = false
			y.computeYMD()
			v := daysAfterJan01(&y)/7 + 1
			write2(&sb, v)
		case 'W':
			v := (daysAfterJan01(&x) - daysAfterMonday(&x) + 7) / 7
			write2(&sb, v)
		case 'Y':
			// %04d: the sign counts toward the four-character width.
			sb.WriteString(year4(x.Y))
		case '%':
			sb.WriteByte('%')
		default:
			return format.Value{Kind: format.ValueNull}, nil
		}
	}
	return format.Value{Kind: format.ValueText, Bytes: []byte(sb.String())}, nil
}

// sqliteTimeFuncs is the dispatch used by the registered DATE/TIME/
// DATETIME/JULIANDAY/UNIXEPOCH/STRFTIME scalars.
func sqliteTimeFunc(name string, args []format.Value, now time.Time) (format.Value, error) {
	switch name {
	case "DATE":
		return sqliteDateFunc("date", args, now)
	case "TIME":
		return sqliteDateFunc("time", args, now)
	case "DATETIME":
		return sqliteDateFunc("datetime", args, now)
	case "JULIANDAY":
		return sqliteDateFunc("julianday", args, now)
	case "UNIXEPOCH":
		return sqliteDateFunc("unixepoch", args, now)
	case "STRFTIME":
		return sqliteStrftime(args, now)
	case "TIMEDIFF":
		return sqliteTimeDiff(args, now)
	}
	return format.Value{Kind: format.ValueNull}, nil
}

var _ = math.Abs
