package orm_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// TestGORM_MigratorOperations exercises the schema-mutation half of the
// Migrator API: column types, renames, drops, constraints, current database
// and index enumeration.
func TestGORM_MigratorOperations(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.AutoMigrate(&ormUser{}, &ormGroup{}))

	// ColumnTypes reflects the migrated schema through sqlite_master DDL.
	cols, err := gdb.Migrator().ColumnTypes(&ormUser{})
	require.NoError(t, err)
	byName := make(map[string]gorm.ColumnType, len(cols))
	for _, c := range cols {
		byName[c.Name()] = c
	}
	require.Contains(t, byName, "id")
	pk, ok := byName["id"].PrimaryKey()
	require.True(t, ok)
	require.True(t, pk)
	require.Contains(t, byName, "name")
	require.Contains(t, byName, "joined_at")

	// RenameColumn rewrites the column; the data survives.
	require.NoError(t, gdb.Create(&ormUser{Name: "alice", Age: 30}).Error)
	require.NoError(t, gdb.Migrator().RenameColumn(&ormUser{}, "name", "full_name"))
	require.True(t, gdb.Migrator().HasColumn(&ormUser{}, "full_name"))
	require.False(t, gdb.Migrator().HasColumn(&ormUser{}, "name"))
	var fullName string
	require.NoError(t, gdb.Model(&ormUser{}).Where("full_name = ?", "alice").Pluck("full_name", &fullName).Error)
	require.Equal(t, "alice", fullName)

	// GetIndexes enumerates secondary indexes through the table-valued
	// pragma functions before any table recreation.
	indexes, err := gdb.Migrator().GetIndexes(&ormUser{})
	require.NoError(t, err)
	names := make([]string, 0, len(indexes))
	for _, idx := range indexes {
		names = append(names, idx.Name())
	}
	require.Contains(t, names, "idx_orm_users_name")

	// DropColumn removes a column (the sqlite driver recreates the table).
	// The v1.6.0 driver's recreateTable does not carry the secondary
	// indexes over (verified against real SQLite), so they are gone
	// afterwards.
	require.NoError(t, gdb.Migrator().DropColumn(&ormUser{}, "bio"))
	require.False(t, gdb.Migrator().HasColumn(&ormUser{}, "bio"))
	var count int64
	require.NoError(t, gdb.Model(&ormUser{}).Count(&count).Error)
	require.Equal(t, int64(1), count)
	indexes, err = gdb.Migrator().GetIndexes(&ormUser{})
	require.NoError(t, err)
	require.Empty(t, indexes)

	// RenameTable round-trips the physical table name.
	require.NoError(t, gdb.Migrator().RenameTable("orm_groups", "orm_groups_old"))
	require.True(t, gdb.Migrator().HasTable("orm_groups_old"))
	require.False(t, gdb.Migrator().HasTable("orm_groups"))
	require.NoError(t, gdb.Migrator().RenameTable("orm_groups_old", "orm_groups"))
	require.True(t, gdb.Migrator().HasTable("orm_groups"))

	// DropTable removes a whole table.
	require.NoError(t, gdb.Migrator().DropTable("orm_groups"))
	require.False(t, gdb.Migrator().HasTable("orm_groups"))

	// HasConstraint matches named CHECK and FK constraints in sqlite_master.
	require.NoError(t, gdb.Exec("CREATE TABLE hc(a INTEGER, b INTEGER, CONSTRAINT chk_b CHECK (b > 0))").Error)
	require.True(t, gdb.Migrator().HasConstraint("hc", "chk_b"))
	require.False(t, gdb.Migrator().HasConstraint("hc", "chk_missing"))
	require.NoError(t, gdb.Exec("CREATE TABLE hc2(a INTEGER, b INTEGER, CONSTRAINT fk_b FOREIGN KEY (b) REFERENCES hc(a))").Error)
	require.True(t, gdb.Migrator().HasConstraint("hc2", "fk_b"))

	// CurrentDatabase reports the main schema from PRAGMA database_list.
	require.Equal(t, "main", gdb.Migrator().CurrentDatabase())

}
