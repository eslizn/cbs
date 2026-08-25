package orm_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// TestGORM_FirstOrAndScan exercises the find-or-create helpers, row-wise
// scanning, batch iteration and transaction savepoints.
func TestGORM_FirstOrAndScan(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.AutoMigrate(&ormUser{}))

	// FirstOrCreate inserts when the row is missing.
	first := ormUser{Name: "foc", Age: 1}
	require.NoError(t, gdb.Where(ormUser{Name: "foc"}).FirstOrCreate(&first).Error)
	require.NotZero(t, first.ID)

	// FirstOrCreate finds the existing row and leaves it untouched.
	again := ormUser{Name: "foc", Age: 99}
	require.NoError(t, gdb.Where(ormUser{Name: "foc"}).FirstOrCreate(&again).Error)
	require.Equal(t, first.ID, again.ID)
	require.Equal(t, 1, again.Age)

	// Attrs apply only on create; Assign always updates the record.
	withAttrs := ormUser{Name: "foc"}
	require.NoError(t, gdb.Where(ormUser{Name: "foc"}).Attrs(ormUser{Age: 50}).FirstOrCreate(&withAttrs).Error)
	require.Equal(t, first.ID, withAttrs.ID)
	require.Equal(t, 1, withAttrs.Age)
	require.NoError(t, gdb.Where(ormUser{Name: "foc"}).Assign(ormUser{Age: 42}).FirstOrCreate(&withAttrs).Error)
	require.Equal(t, 42, withAttrs.Age)

	// FirstOrInit fills the struct without writing.
	init := ormUser{Name: "missing"}
	require.NoError(t, gdb.Where(ormUser{Name: "missing"}).FirstOrInit(&init).Error)
	require.Zero(t, init.ID)
	var count int64
	require.NoError(t, gdb.Model(&ormUser{}).Count(&count).Error)
	require.Equal(t, int64(1), count)

	// ScanRows iterates a raw query row by row into a struct.
	require.NoError(t, gdb.Create(&ormUser{Name: "sr", Age: 7}).Error)
	rows, err := gdb.Model(&ormUser{}).Where("name = ?", "sr").Order("age").Rows()
	require.NoError(t, err)
	defer rows.Close()
	type scanRow struct {
		Name string
		Age  int
	}
	var scanned []scanRow
	for rows.Next() {
		var r scanRow
		require.NoError(t, gdb.ScanRows(rows, &r))
		scanned = append(scanned, r)
	}
	require.Equal(t, []scanRow{{Name: "sr", Age: 7}}, scanned)
}

// TestGORM_BatchesAndTransactions covers FindInBatches and nested
// transactions with savepoints.
func TestGORM_BatchesAndTransactions(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.AutoMigrate(&ormUser{}))
	for i := 0; i < 7; i++ {
		require.NoError(t, gdb.Create(&ormUser{Name: string(rune('a' + i)), Age: i}).Error)
	}

	// FindInBatches processes the result set in fixed-size batches via
	// keyset pagination (WHERE id > last). dest holds each batch's rows.
	var batches, processed int
	var dest []ormUser
	require.NoError(t, gdb.Model(&ormUser{}).Order("age").
		FindInBatches(&dest, 3, func(tx *gorm.DB, batch int) error {
			batches++
			processed += len(dest)
			return nil
		}).Error)
	require.Equal(t, 3, batches)
	require.Equal(t, 7, processed)

	// Nested transactions roll back to the savepoint, not the whole tx.
	require.NoError(t, gdb.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Create(&ormUser{Name: "outer", Age: 100}).Error)
		err := tx.Transaction(func(inner *gorm.DB) error {
			require.NoError(t, inner.Create(&ormUser{Name: "inner", Age: 101}).Error)
			return gorm.ErrInvalidTransaction
		})
		require.ErrorIs(t, err, gorm.ErrInvalidTransaction)
		return nil
	}))
	var count int64
	require.NoError(t, gdb.Model(&ormUser{}).Where("name IN ?", []string{"outer", "inner"}).Count(&count).Error)
	require.Equal(t, int64(1), count)
	require.NoError(t, gdb.Model(&ormUser{}).Where("name = ?", "outer").Count(&count).Error)
	require.Equal(t, int64(1), count)

	// Manual Savepoint / RollbackTo round trip (GORM issues SAVEPOINT and
	// ROLLBACK TO; the savepoint is released with the transaction).
	require.NoError(t, gdb.Transaction(func(tx *gorm.DB) error {
		require.NoError(t, tx.Create(&ormUser{Name: "sp-keep", Age: 1}).Error)
		require.NoError(t, tx.SavePoint("sp1").Error)
		require.NoError(t, tx.Create(&ormUser{Name: "sp-drop", Age: 2}).Error)
		require.NoError(t, tx.RollbackTo("sp1").Error)
		require.NoError(t, tx.Create(&ormUser{Name: "sp-after", Age: 3}).Error)
		return nil
	}))
	require.NoError(t, gdb.Model(&ormUser{}).Where("name = ?", "sp-drop").Count(&count).Error)
	require.Equal(t, int64(0), count)
	require.NoError(t, gdb.Model(&ormUser{}).Where("name IN ?", []string{"sp-keep", "sp-after"}).Count(&count).Error)
	require.Equal(t, int64(2), count)
}

// TestGORM_QueryShapes covers Distinct+Count, HAVING without GROUP BY,
// mixed Raw/Exec and RETURNING on UPDATE/DELETE.
func TestGORM_QueryShapes(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.AutoMigrate(&ormUser{}))
	require.NoError(t, gdb.Create(&[]ormUser{
		{Name: "a1", Age: 1},
		{Name: "a2", Age: 2},
		{Name: "b1", Age: 3},
	}).Error)

	// Distinct + Count.
	var count int64
	require.NoError(t, gdb.Model(&ormUser{}).Distinct("name").Count(&count).Error)
	require.Equal(t, int64(3), count)
	require.NoError(t, gdb.Model(&ormUser{}).Distinct("age").Count(&count).Error)
	require.Equal(t, int64(3), count)

	// HAVING without GROUP BY applies to the aggregate of all rows. Scan
	// leaves the destination untouched for an empty result, so the filtered
	// case is observed through Row().Scan (sql.ErrNoRows).
	require.NoError(t, gdb.Model(&ormUser{}).Select("SUM(age) as total").
		Having("SUM(age) > ?", 5).Row().Scan(&count))
	require.Equal(t, int64(6), count)
	require.ErrorIs(t, gdb.Model(&ormUser{}).Select("SUM(age) as total").
		Having("SUM(age) > ?", 99).Row().Scan(&count), sql.ErrNoRows)

	// Raw + Exec mix on the same connection.
	var name string
	require.NoError(t, gdb.Raw("SELECT name FROM orm_users WHERE age = ?", 1).Scan(&name).Error)
	require.Equal(t, "a1", name)
	require.NoError(t, gdb.Exec("UPDATE orm_users SET age = age + 10 WHERE age = ?", 3).Error)
	require.NoError(t, gdb.Model(&ormUser{}).Where("age = ?", 13).Pluck("name", &name).Error)
	require.Equal(t, "b1", name)

	// UPDATE ... RETURNING reports the affected row's new value (the
	// sqlite dialector emits RETURNING only when the clause is present;
	// GORM scans the returned columns back into the Model value).
	var updated ormUser
	require.NoError(t, gdb.Model(&updated).
		Clauses(clause.Returning{Columns: []clause.Column{{Name: "age"}}}).
		Where("name = ?", "a1").
		Update("age", gorm.Expr("age + 1")).Error)
	require.Equal(t, 2, updated.Age)
	require.NoError(t, gdb.Model(&ormUser{}).Where("name = ?", "a1").Pluck("age", &count).Error)
	require.Equal(t, int64(2), count)

	// DELETE ... RETURNING reports the deleted row.
	var deleted ormUser
	require.NoError(t, gdb.Clauses(clause.Returning{Columns: []clause.Column{{Name: "age"}}}).
		Where("name = ?", "a2").Delete(&deleted).Error)
	require.Equal(t, 2, deleted.Age)
	require.NoError(t, gdb.Model(&ormUser{}).Where("name = ?", "a2").Count(&count).Error)
	require.Equal(t, int64(0), count)
}
