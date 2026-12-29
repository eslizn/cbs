package driver_test

import (
	"path/filepath"
	"testing"
)

// TestBattery41_VacuumIntoReindex drives VACUUM INTO into a fresh path,
// REINDEX on tables and indexes.
func TestBattery41_VacuumIntoReindex(t *testing.T) {
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "vac-main.db")
	db, err := sqlOpen(t, mainPath+"?mode=rwc")
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dir, "vac-into.db")
	batteryOK(t, db,
		"CREATE TABLE vt(a INTEGER PRIMARY KEY, b TEXT)",
		"INSERT INTO vt VALUES (1, 'x'), (2, 'y')",
		"CREATE INDEX vt_b ON vt(b)",
		"CREATE TABLE ve(a INTEGER)",
		"VACUUM INTO '"+target+"'",
	)
	batteryVal(t, db, "SELECT count(*) FROM vt", int64(2))
	batteryErr(t, db, "VACUUM INTO '"+target+"'", "existing file")
	batteryOK(t, db, "REINDEX vt", "REINDEX vt_b")
	batteryErr(t, db, "REINDEX no_such_table", "unable to identify")
}
