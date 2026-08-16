package conformance_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/eslizn/cbs/internal/conformance/protocol"
	"github.com/eslizn/cbs/internal/conformance/reference"
)

// TestReferenceTracer_DateTime sweeps the date/time function surface —
// parsing, modifiers, strftime substitutions, ranges and error behavior —
// against the pinned reference. Deterministic inputs only: "now" and
// localtime-dependent cases are excluded because the two engines observe
// the clock at slightly different instants.
func TestReferenceTracer_DateTime(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	referenceRunner := filepath.Join(t.TempDir(), "sqlite-reference-runner")
	if err := reference.Build(ctx, referenceRunner); err != nil {
		t.Fatal(err)
	}
	cbsRunner := buildCBSRunner(t, ctx)

	referenceClient, err := protocol.Start(ctx, referenceRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer referenceClient.Close()
	cbsClient, err := protocol.Start(ctx, cbsRunner)
	if err != nil {
		t.Fatal(err)
	}
	defer cbsClient.Close()
	dir := t.TempDir()
	mustCall(t, ctx, referenceClient, protocol.Request{Op: "open", Path: filepath.Join(dir, "reference.db"), Mode: "rwc"})
	mustCall(t, ctx, cbsClient, protocol.Request{Op: "open", Path: filepath.Join(dir, "cbs.db"), Mode: "rwc"})

	cases := []struct {
		id  string
		sql string
	}{
		// ---- basic parsing. ----
		{id: "date.basic", sql: "SELECT date('2024-03-15'), date('2024-03-15 12:30:45'), date('2024-03-15T12:30:45')"},
		{id: "date.only_time", sql: "SELECT date('12:30:45'), date('12:30')"},
		{id: "time.basic", sql: "SELECT time('2024-03-15 12:30:45'), time('12:30:45'), time('2024-03-15')"},
		{id: "datetime.basic", sql: "SELECT datetime('2024-03-15 12:30:45'), datetime('2024-03-15'), datetime('12:30:45')"},
		{id: "julianday.basic", sql: "SELECT julianday('2024-03-15'), julianday('2024-03-15 12:00:00')"},
		{id: "julianday.num", sql: "SELECT julianday(2450000.5), julianday(2450000), julianday(0), julianday(5373484.4999999)"},
		{id: "julianday.float", sql: "SELECT julianday('2024-01-01 00:00:00'), julianday('2024-01-01 12:00:00')"},
		{id: "unixepoch.basic", sql: "SELECT unixepoch('1970-01-01 00:00:00'), unixepoch('2024-03-15 12:30:45')"},
		{id: "unixepoch.neg", sql: "SELECT unixepoch('1969-12-31 23:59:59'), unixepoch('1950-06-15 10:00:00')"},
		{id: "unixepoch.raw", sql: "SELECT unixepoch(0), unixepoch(1000000000), unixepoch(1700000000)"},
		{id: "unixepoch.frac", sql: "SELECT unixepoch('2024-03-15 12:30:45.123', 'subsec')"},
		{id: "parse.tz", sql: "SELECT datetime('2024-03-15 12:30:45+05:00'), datetime('2024-03-15 12:30:45-05:00'), datetime('2024-03-15T12:30:45Z')"},
		{id: "parse.tz_hours", sql: "SELECT datetime('2024-03-15 12:30:45+14:00'), datetime('2024-03-15 12:30:45-12:00')"},
		{id: "parse.space_pad", sql: "SELECT date('  2024-03-15  '), datetime('2024-03-15 12:30:45  ')"},
		{id: "parse.frac", sql: "SELECT datetime('2024-03-15 12:30:45.999'), datetime('2024-03-15 12:30:45.123456')"},
		{id: "parse.frac2", sql: "SELECT time('2024-03-15 12:30:45.5'), datetime('2024-03-15 12:30:45.000')"},
		{id: "parse.leap", sql: "SELECT date('2024-02-29'), date('2023-02-29'), date('2024-02-30'), date('2023-02-28')"},
		{id: "parse.leap2", sql: "SELECT date('2024-02-31'), date('2024-04-31'), date('2023-04-31')"},
		{id: "parse.year0", sql: "SELECT date('0000-01-01'), date('-0001-01-01'), datetime('-4713-11-24 12:00:00')"},
		{id: "parse.year9999", sql: "SELECT date('9999-12-31'), datetime('9999-12-31 23:59:59')"},
		{id: "parse.no_time", sql: "SELECT time('2024-03-15 25:00:00'), time('2024-03-15 12:60:00'), time('2024-03-15 12:30:60')"},

		// ---- modifiers. ----
		{id: "mod.days", sql: "SELECT date('2024-03-15', '+1 day'), date('2024-03-15', '-1 day'), date('2024-03-15', '+30 days')"},
		{id: "mod.hours", sql: "SELECT datetime('2024-03-15 12:00:00', '+6 hours'), datetime('2024-03-15 12:00:00', '-6 hours')"},
		{id: "mod.minutes", sql: "SELECT datetime('2024-03-15 12:00:00', '+90 minutes')"},
		{id: "mod.seconds", sql: "SELECT datetime('2024-03-15 12:00:00', '+45.5 seconds'), datetime('2024-03-15 12:00:00', '+1.25 seconds')"},
		{id: "mod.months", sql: "SELECT date('2024-01-31', '+1 month'), date('2024-01-31', '+2 months'), date('2023-01-31', '+1 month')"},
		{id: "mod.months_neg", sql: "SELECT date('2024-03-31', '-1 month'), date('2024-03-31', '-2 months')"},
		{id: "mod.years", sql: "SELECT date('2024-02-29', '+1 year'), date('2024-02-29', '+4 years'), date('2024-03-15', '+10 years')"},
		{id: "mod.years_neg", sql: "SELECT date('2024-02-29', '-1 year'), date('2024-02-29', '-4 years')"},
		{id: "mod.chain", sql: "SELECT date('2024-01-15', '+1 month', '-1 day'), date('2024-01-15', '+1 month', '+1 day')"},
		{id: "mod.start_of_month", sql: "SELECT date('2024-03-15', 'start of month'), date('2024-03-15 12:30:45', 'start of month')"},
		{id: "mod.start_of_year", sql: "SELECT date('2024-03-15', 'start of year'), datetime('2024-03-15 12:30:45', 'start of year')"},
		{id: "mod.start_of_day", sql: "SELECT datetime('2024-03-15 12:30:45', 'start of day'), date('2024-03-15 12:30:45', 'start of day')"},
		{id: "mod.start_of_month_leap", sql: "SELECT date('2024-02-29', 'start of month'), date('2023-02-29', 'start of month')"},
		{id: "mod.weekday", sql: "SELECT date('2024-03-15', 'weekday 0'), date('2024-03-15', 'weekday 1'), date('2024-03-15', 'weekday 6')"},
		{id: "mod.weekday_same", sql: "SELECT date('2024-03-17', 'weekday 0'), date('2024-03-17', 'weekday 1')"},
		{id: "mod.weekday_neg", sql: "SELECT date('2024-03-15', 'weekday -1'), date('2024-03-15', 'weekday 7')"},
		{id: "mod.ceiling", sql: "SELECT date('2024-02-30', 'ceiling'), date('2024-02-31', 'ceiling'), date('2024-04-31', 'ceiling')"},
		{id: "mod.floor", sql: "SELECT date('2024-02-30', 'floor'), date('2024-02-31', 'floor'), date('2024-04-31', 'floor')"},
		{id: "mod.unixepoch", sql: "SELECT datetime(0, 'unixepoch'), datetime(1000000000, 'unixepoch'), datetime(1700000000, 'unixepoch')"},
		{id: "mod.unixepoch_neg", sql: "SELECT datetime(-1, 'unixepoch'), datetime(-86400, 'unixepoch')"},
		{id: "mod.unixepoch_frac", sql: "SELECT datetime(1700000000.5, 'unixepoch')"},
		{id: "mod.auto", sql: "SELECT datetime(0, 'auto'), datetime(2450000.5, 'auto'), datetime('2024-03-15', 'auto')"},
		{id: "mod.julianday", sql: "SELECT date(2450000.5, 'julianday'), date(0, 'julianday')"},
		{id: "mod.add_dates", sql: "SELECT date('2024-03-15', '+2024-01-01'), date('2024-03-15', '-2024-01-01')"},
		{id: "mod.add_dates2", sql: "SELECT date('2024-03-15', '+0001-02-03'), date('2024-03-15', '-0001-02-03')"},
		{id: "mod.add_datetime", sql: "SELECT datetime('2024-03-15 12:00:00', '+01:30:00'), datetime('2024-03-15 12:00:00', '-00:15:30.5')"},
		{id: "mod.add_hms", sql: "SELECT datetime('2024-03-15 12:00:00', '+1:00:00'), datetime('2024-03-15 12:00:00', '+0:00:01')"},
		{id: "mod.frac_seconds_chain", sql: "SELECT datetime('2024-03-15', '+0.5 days'), datetime('2024-03-15 12:00:00', '+0.5 seconds')"},
		{id: "mod.subsec", sql: "SELECT datetime('2024-03-15 12:30:45.123456', 'subsec'), time('2024-03-15 12:30:45.123456', 'subsec'), unixepoch('2024-03-15 12:30:45.123456', 'subsec')"},
		{id: "mod.subsec2", sql: "SELECT strftime('%s', '2024-03-15 12:30:45.123456', 'subsec')"},

		// ---- strftime. ----
		{id: "strftime.basic", sql: "SELECT strftime('%Y-%m-%d %H:%M:%S', '2024-03-15 12:30:45')"},
		{id: "strftime.all", sql: "SELECT strftime('%d|%e|%f|%F|%H|%I|%j|%J|%m|%M|%p|%R|%S|%T|%u|%w|%U|%W|%Y', '2024-03-15 12:30:45')"},
		{id: "strftime.all2", sql: "SELECT strftime('%d|%e|%f|%F|%H|%I|%j|%J|%m|%M|%p|%R|%S|%T|%u|%w|%U|%W|%Y', '2024-12-31 23:59:59')"},
		{id: "strftime.week", sql: "SELECT strftime('%W|%U|%V|%G|%g', '2024-01-01'), strftime('%W|%U|%V|%G|%g', '2024-12-31'), strftime('%W|%U|%V|%G|%g', '2023-01-01')"},
		{id: "strftime.week2", sql: "SELECT strftime('%W|%U|%V|%G|%g', '2021-01-01'), strftime('%W|%U|%V|%G|%g', '2021-12-31')"},
		{id: "strftime.hms", sql: "SELECT strftime('%H|%k|%I|%l|%p|%P', '2024-03-15 00:30:45'), strftime('%H|%k|%I|%l|%p|%P', '2024-03-15 12:30:45'), strftime('%H|%k|%I|%l|%p|%P', '2024-03-15 23:30:45')"},
		{id: "strftime.frac", sql: "SELECT strftime('%f', '2024-03-15 12:30:45.123'), strftime('%f', '2024-03-15 12:30:45')"},
		{id: "strftime.epoch", sql: "SELECT strftime('%s', '1970-01-01 00:00:00'), strftime('%s', '2024-03-15 12:30:45'), strftime('%s', '1969-12-31 23:59:59')"},
		{id: "strftime.neg_year", sql: "SELECT strftime('%Y-%m-%d', '-0001-06-15'), strftime('%j', '-0001-06-15')"},
		{id: "strftime.day_of_year", sql: "SELECT strftime('%j', '2024-01-01'), strftime('%j', '2024-12-31'), strftime('%j', '2023-12-31')"},
		{id: "strftime.pct", sql: "SELECT strftime('100%% %Y', '2024-03-15')"},
		{id: "strftime.empty_fmt", sql: "SELECT strftime('', '2024-03-15')"},
		{id: "strftime.no_pct", sql: "SELECT strftime('hello', '2024-03-15')"},
		{id: "strftime.bad_spec", sql: "SELECT strftime('%Q', '2024-03-15')"},

		// ---- NULL and error behavior. ----
		{id: "null.basic", sql: "SELECT date(NULL), time(NULL), datetime(NULL), julianday(NULL), unixepoch(NULL), strftime('%Y', NULL)"},
		{id: "null.modifier", sql: "SELECT date('2024-03-15', NULL), date(NULL, '+1 day')"},
		{id: "error.garbage", sql: "SELECT date('garbage'), date('2024-13-01'), date('2024-00-01'), date('2024-01-00')"},
		{id: "error.garbage2", sql: "SELECT date('2024-01-01 12:30:45.123.456'), date('12:30:45.123.456')"},
		{id: "error.bad_mod", sql: "SELECT date('2024-03-15', 'bogus'), date('2024-03-15', '+1 fortnight')"},
		{id: "error.bad_mod2", sql: "SELECT date('2024-03-15', 'start of fortnight'), date('2024-03-15', 'weekday 8'), date('2024-03-15', 'weekday 1.5')"},
		{id: "error.unixepoch_mod", sql: "SELECT datetime('2024-03-15', 'unixepoch'), datetime(0, 'unixepoch', 'unixepoch')"},
		{id: "error.auto_mod", sql: "SELECT date(0, 'auto', 'auto')"},
		{id: "error.range", sql: "SELECT date('-4714-01-01'), date('10000-01-01'), datetime('9999-12-31 23:59:60')"},
		{id: "error.range2", sql: "SELECT julianday(5373485.0), datetime(464269060800000.0, 'unixepoch')"},
		{id: "error.tz", sql: "SELECT datetime('2024-03-15 12:30:45+25:00'), datetime('2024-03-15 12:30:45+1:00')"},

		// ---- deterministic "now"-free timestamp computations. ----
		{id: "julian.unix_roundtrip", sql: "SELECT julianday('1970-01-01 00:00:00'), julianday('2000-01-01 12:00:00'), julianday('1960-01-01 00:00:00')"},
		{id: "datetime.leap_chain", sql: "SELECT datetime('2024-02-28 23:59:59', '+1 second'), datetime('2024-02-28 23:59:59', '+2 seconds')"},
		{id: "datetime.midnight", sql: "SELECT datetime('2024-03-15 00:00:00', '-1 second'), date('2024-03-15 00:00:00', '-1 second')"},
		{id: "datetime.year_end", sql: "SELECT datetime('2024-12-31 23:59:59', '+1 second'), date('2024-12-31', '+1 day'), date('2024-12-31', '+2 days')"},
		{id: "date.days_in_month", sql: "SELECT date('2024-01-15', '+16 days'), date('2024-02-15', '+14 days'), date('2024-02-15', '+15 days')"},
	}

	for _, c := range cases {
		compareSuccessOrError(t, ctx, "dt."+c.id, referenceClient, cbsClient,
			protocol.Request{Op: "query", SQL: c.sql})
	}
}
