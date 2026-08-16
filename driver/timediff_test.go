package driver_test

import "testing"

func TestTimediff(t *testing.T) {
	db := batteryDB(t)
	batteryVal(t, db, "SELECT timediff('2023-03-15', '2023-02-15')", "+0000-01-00 00:00:00.000")
	batteryVal(t, db, "SELECT timediff('2023-02-15', '2023-03-15')", "-0000-01-00 00:00:00.000")
	batteryVal(t, db, "SELECT timediff('2024-03-01 01:02:03.400', '2024-02-28 00:00:00.000')", "+0000-00-02 01:02:03.400")
	batteryVal(t, db, "SELECT datetime('2023-02-15', timediff('2023-03-15', '2023-02-15'))", "2023-03-15 00:00:00")
	batteryVal(t, db, "SELECT timediff(NULL, '2024-01-01')", nil)
	for _, tc := range []struct {
		a, b, want string
	}{
		{"2023-03-01", "2023-01-31", "+0000-00-29 00:00:00.000"},
		{"2024-03-01", "2024-01-31", "+0000-00-30 00:00:00.000"},
		{"2024-02-29", "2023-02-28", "+0001-00-01 00:00:00.000"},
		{"2023-01-31", "2023-03-01", "-0000-01-01 00:00:00.000"},
	} {
		batteryVal(t, db, "SELECT timediff('"+tc.a+"', '"+tc.b+"')", tc.want)
		batteryVal(t, db, "SELECT datetime('"+tc.b+"', timediff('"+tc.a+"', '"+tc.b+"'))", tc.a+" 00:00:00")
	}
}
