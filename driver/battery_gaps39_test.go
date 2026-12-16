package driver_test

// Gap-closing battery tests (task 52) part 39: date/time functions —
// strftime format specifiers, modifiers, numeric modifiers and error
// paths (exec/datetime.go).

import (
	"testing"
)

// TestBattery39_StrftimeSpecifiers drives every strftime conversion.
func TestBattery39_StrftimeSpecifiers(t *testing.T) {
	db := batteryDB(t)
	batteryVal(t, db, "SELECT strftime('%d/%e/%m/%M', '2001-02-03 04:05:06')", "03/ 3/02/05")
	batteryVal(t, db, "SELECT strftime('%H:%k:%I:%l', '2001-02-03 15:05:06')", "15:15:03: 3")
	batteryVal(t, db, "SELECT strftime('%H:%k:%I:%l', '2001-02-03 23:05:06')", "23:23:11:11")
	batteryVal(t, db, "SELECT strftime('%p', '2001-02-03 15:00:00')", "PM")
	batteryVal(t, db, "SELECT strftime('%P', '2001-02-03 03:00:00')", "am")
	batteryVal(t, db, "SELECT strftime('%R:%T', '2001-02-03 15:05:06')", "15:05:15:05:06")
	batteryVal(t, db, "SELECT strftime('%F', '2001-02-03')", "2001-02-03")
	batteryVal(t, db, "SELECT strftime('%Y-%m-%d %H:%M:%S', '2001-02-03 15:05:06')", "2001-02-03 15:05:06")
	batteryVal(t, db, "SELECT strftime('%j', '2001-03-01')", "060")
	batteryVal(t, db, "SELECT strftime('%u', '2001-01-07')", "7")
	batteryVal(t, db, "SELECT strftime('%w', '2001-01-07')", "0")
	batteryVal(t, db, "SELECT strftime('%U', '2001-01-07')", "01")
	batteryVal(t, db, "SELECT strftime('%W', '2001-01-08')", "02")
	batteryVal(t, db, "SELECT strftime('%V', '2001-01-01')", "01")
	batteryVal(t, db, "SELECT strftime('%G', '2001-01-01')", "2001")
	batteryVal(t, db, "SELECT strftime('%g', '2001-01-01')", "01")
	batteryVal(t, db, "SELECT strftime('%%', '2001-01-01')", "%")
	batteryVal(t, db, "SELECT strftime('a%db', '2001-01-01')", "a01b")
	// Fractional seconds and subsec mode.
	batteryVal(t, db, "SELECT strftime('%f', '12:00:00.500')", "00.500")
	batteryVal(t, db, "SELECT strftime('%S', '12:00:00.900')", "00")
	batteryVal(t, db, "SELECT strftime('%s', '2001-02-03 04:05:06', 'subsec')", "981173106.000")
	batteryVal(t, db, "SELECT unixepoch('2001-02-03 04:05:06', 'subsec')", 981173106.0)
	// Negative and padded years (SQLite 3.55.0 pads negative years to 4 digits after '-').
	batteryVal(t, db, "SELECT datetime('-0001-02-03 04:05:06')", "-0001-02-03 04:05:06")
	batteryVal(t, db, "SELECT strftime('%Y', '-0001-02-03')", "-0001")
	// NULL/invalid format results.
	batteryVal(t, db, "SELECT strftime('%x', '2001-01-01')", nil)
	batteryVal(t, db, "SELECT strftime(NULL, '2001-01-01')", nil)
	batteryVal(t, db, "SELECT strftime('%Y', NULL)", nil)
	// Zero-argument functions use the current time.
	batteryScan(t, db,
		"SELECT date()", "SELECT time()", "SELECT datetime()", "SELECT julianday()", "SELECT unixepoch()",
		"SELECT strftime('%Y', 'now')", "SELECT strftime('%Y-%m-%d %H:%M:%f', 'now', 'utc')",
	)
}

// TestBattery39_DateTimeModifiers drives start-of, weekday, localtime,
// utc, ceiling/floor, auto/julianday/unixepoch and subsec modifiers.
func TestBattery39_DateTimeModifiers(t *testing.T) {
	db := batteryDB(t)
	batteryVal(t, db, "SELECT date('2001-02-15', 'start of month')", "2001-02-01")
	batteryVal(t, db, "SELECT date('2001-02-15', 'start of year')", "2001-01-01")
	batteryVal(t, db, "SELECT date('2001-02-15', 'start of day')", "2001-02-15")
	batteryVal(t, db, "SELECT date('2001-02-15', 'weekday 1')", "2001-02-19")
	batteryScan(t, db,
		"SELECT date('2001-02-15 12:00:00', 'ceiling')", "SELECT date('2001-02-15 12:00:00', 'floor')",
	)
	batteryVal(t, db, "SELECT date('2001-02-15 12:00:00', 'auto')", "2001-02-15")
	batteryVal(t, db, "SELECT datetime(981173106, 'unixepoch')", "2001-02-03 04:05:06")
	batteryVal(t, db, "SELECT julianday(2451544.5, 'julianday')", 2451544.5)
	batteryVal(t, db, "SELECT datetime('2001-02-03 04:05:06', 'subsec')", "2001-02-03 04:05:06.000")
	batteryVal(t, db, "SELECT time('12:34:56.789', 'subsec')", "12:34:56.789")
	batteryVal(t, db, "SELECT date('2001-02-15', 'subsecond')", "2001-02-15")
	batteryScan(t, db,
		"SELECT date('now', 'localtime')", "SELECT date('now', 'utc')",
		"SELECT datetime('2001-02-15 12:00:00', 'localtime')", "SELECT datetime('2001-02-15 12:00:00', 'utc')",
		"SELECT time('12:00:00', 'subsec')", "SELECT datetime('2001-02-03 04:05:06', 'subsecond')",
	)
	// Error paths: bad/out-of-range modifiers yield NULL.
	batteryVal(t, db, "SELECT date('2001-02-15', 'weekday 7')", nil)
	batteryVal(t, db, "SELECT date('2001-02-15', 'weekday 1.5')", nil)
	batteryVal(t, db, "SELECT date('2001-02-15', 'start of hour')", nil)
	batteryVal(t, db, "SELECT date('2001-02-15', 'julianday')", nil)
	batteryVal(t, db, "SELECT date('2001-02-15', 'unixepoch')", nil)
	batteryVal(t, db, "SELECT date(2451544.5, '+1 day', 'auto')", nil)
	batteryVal(t, db, "SELECT date(2451544.5, '+1 day', 'julianday')", nil)
	batteryVal(t, db, "SELECT date(2451544.5, '+1 day', 'unixepoch')", nil)
	batteryVal(t, db, "SELECT date('2001-02-15', 'weekday')", nil)
	batteryVal(t, db, "SELECT date('2001-02-15', 'start of')", nil)
	batteryVal(t, db, "SELECT date('2001-02-15', 'subsec', 'subsec')", "2001-02-15")
	batteryVal(t, db, "SELECT datetime('2001-02-15', '+1 fortnight')", nil)
	batteryVal(t, db, "SELECT date('not a date')", nil)
	batteryVal(t, db, "SELECT date(NULL)", nil)
}

// TestBattery39_NumericModifiers drives NNN units, YYYY-MM-DD and
// HH:MM:SS numeric modifiers plus fractional and plural forms.
func TestBattery39_NumericModifiers(t *testing.T) {
	db := batteryDB(t)
	batteryVal(t, db, "SELECT date('2001-01-31', '+1 month')", "2001-03-03")
	batteryVal(t, db, "SELECT date('2001-01-31', '+1 months')", "2001-03-03")
	batteryVal(t, db, "SELECT date('2001-03-01', '-1 month')", "2001-02-01")
	batteryVal(t, db, "SELECT date('2004-02-29', '+1 year')", "2005-03-01")
	batteryVal(t, db, "SELECT date('2001-02-15', '+7 days')", "2001-02-22")
	batteryVal(t, db, "SELECT datetime('2001-02-15 12:00:00', '-12 hours')", "2001-02-15 00:00:00")
	batteryVal(t, db, "SELECT datetime('2001-02-15 12:00:00', '+90 minutes')", "2001-02-15 13:30:00")
	batteryVal(t, db, "SELECT datetime('2001-02-15 12:00:00', '+30 seconds')", "2001-02-15 12:00:30")
	batteryVal(t, db, "SELECT datetime('2001-02-15 12:00:00', '+1.5 hours')", "2001-02-15 13:30:00")
	batteryVal(t, db, "SELECT datetime('2001-02-15 12:00:00', '+1 day', '+12 hours')", "2001-02-17 00:00:00")
	batteryVal(t, db, "SELECT date('2001-02-15', '+0001-01-01')", "2002-03-16")
	batteryVal(t, db, "SELECT date('2001-02-15', '+0001-02-03')", "2002-04-18")
	batteryVal(t, db, "SELECT date('2001-02-15', '-0001-01-01')", "2000-01-14")
	batteryVal(t, db, "SELECT datetime('2001-02-15 12:00:00', '+01:00:00')", "2001-02-15 13:00:00")
	batteryVal(t, db, "SELECT datetime('2001-02-15 12:00:00', '-01:30:00')", "2001-02-15 10:30:00")
	batteryVal(t, db, "SELECT datetime('2001-02-15 12:00:00', '+00:30:00')", "2001-02-15 12:30:00")
	batteryVal(t, db, "SELECT date('2001-02-15', '+2 years')", "2003-02-15")
	batteryVal(t, db, "SELECT date('2001-02-15', '+1 hour +30 minutes')", nil)
	// Error paths.
	batteryVal(t, db, "SELECT date('2001-02-15', '+')", nil)
	batteryVal(t, db, "SELECT date('2001-02-15', '+13 months 1 day')", nil)
	batteryVal(t, db, "SELECT date('2001-02-15', '3 days')", "2001-02-18")
	batteryVal(t, db, "SELECT datetime('2001-02-15 12:00:00', '+99:00:00')", nil)
	batteryVal(t, db, "SELECT date('2001-02-15', '+1 2')", nil)
	batteryScan(t, db, "SELECT date('2001-02-15', '+99999 days')")
}
