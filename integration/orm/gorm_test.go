package orm_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	gsqlite "gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func openGORM(t *testing.T) *gorm.DB {
	t.Helper()
	gdb, err := gorm.Open(gsqlite.New(gsqlite.Config{Conn: openSQLDB(t)}), &gorm.Config{})
	require.NoError(t, err)
	return gdb
}

type ormUser struct {
	ID        int64   `gorm:"primaryKey"`
	Name      string  `gorm:"uniqueIndex;not null"`
	Age       int     `gorm:"index"`
	Email     string  `gorm:"index"`
	Score     float64 `gorm:"default:0"`
	Active    bool
	JoinedAt  time.Time `gorm:"index"`
	Bio       string    `gorm:"type:text"`
	DeletedAt gorm.DeletedAt
	Profile   ormProfile `gorm:"foreignKey:UserID"`
	Posts     []ormPost  `gorm:"foreignKey:UserID"`
	Groups    []ormGroup `gorm:"many2many:orm_user_groups;"`
}

type ormProfile struct {
	ID     int64 `gorm:"primaryKey"`
	UserID int64 `gorm:"uniqueIndex"`
	City   string
}

type ormPost struct {
	ID     int64 `gorm:"primaryKey"`
	UserID int64 `gorm:"index"`
	Title  string
	Views  int `gorm:"default:0"`
}

type ormGroup struct {
	ID   int64 `gorm:"primaryKey"`
	Name string
}

func TestGORM_MigrateAndSchema(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.AutoMigrate(&ormUser{}, &ormProfile{}, &ormPost{}, &ormGroup{}))
	require.True(t, gdb.Migrator().HasTable("orm_users"))
	require.True(t, gdb.Migrator().HasColumn(&ormUser{}, "name"))
	require.True(t, gdb.Migrator().HasIndex(&ormUser{}, "idx_orm_users_name"))

	// GetTables lists user tables via sqlite_master.
	tables, err := gdb.Migrator().GetTables()
	require.NoError(t, err)
	require.Contains(t, tables, "orm_users")
	require.Contains(t, tables, "orm_posts")

	// A second AutoMigrate is a no-op: HasTable/HasIndex see the objects
	// created by the first run instead of trying to recreate them.
	require.NoError(t, gdb.AutoMigrate(&ormUser{}))

	// Schema evolution: dropping a schema-declared index and letting a
	// follow-up AutoMigrate recreate it keeps the schema consistent.
	require.NoError(t, gdb.Migrator().DropIndex(&ormUser{}, "idx_orm_users_name"))
	require.False(t, gdb.Migrator().HasIndex(&ormUser{}, "idx_orm_users_name"))
	require.NoError(t, gdb.AutoMigrate(&ormUser{}))
	require.True(t, gdb.Migrator().HasIndex(&ormUser{}, "idx_orm_users_name"))
	require.True(t, gdb.Migrator().HasColumn(&ormUser{}, "deleted_at"))
}

func TestGORM_CRUDAndQueryFeatures(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.AutoMigrate(&ormUser{}))

	users := []ormUser{
		{Name: "alice", Age: 30, Email: "alice@example.com", Score: 9.5, Active: true, JoinedAt: time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC), Bio: "hello alice"},
		{Name: "bob", Age: 25, Email: "bob@example.com", Score: 7.25, Active: true, JoinedAt: time.Date(2024, 2, 3, 0, 0, 0, 0, time.UTC), Bio: "bob here"},
		{Name: "carol", Age: 35, Email: "", Score: 6.0, Active: false, JoinedAt: time.Date(2024, 3, 4, 0, 0, 0, 0, time.UTC), Bio: "inactive carol"},
	}
	require.NoError(t, gdb.Create(&users).Error)
	require.NotZero(t, users[0].ID)

	// Where operators: =, IN, LIKE, BETWEEN, IS NULL / NOT NULL, comparison.
	var count int64
	require.NoError(t, gdb.Model(&ormUser{}).Where("age >= ?", 30).Count(&count).Error)
	require.Equal(t, int64(2), count)
	require.NoError(t, gdb.Model(&ormUser{}).Where("name IN ?", []string{"alice", "bob"}).Count(&count).Error)
	require.Equal(t, int64(2), count)
	require.NoError(t, gdb.Model(&ormUser{}).Where("email LIKE ?", "%@example.com").Count(&count).Error)
	require.Equal(t, int64(2), count)
	require.NoError(t, gdb.Model(&ormUser{}).Where("age BETWEEN ? AND ?", 24, 30).Count(&count).Error)
	require.Equal(t, int64(2), count)
	require.NoError(t, gdb.Model(&ormUser{}).Where("email = ''").Count(&count).Error)
	require.Equal(t, int64(1), count)
	require.NoError(t, gdb.Model(&ormUser{}).Where("bio IS NOT NULL").Count(&count).Error)
	require.Equal(t, int64(3), count)
	require.NoError(t, gdb.Model(&ormUser{}).Where("active = ?", false).Count(&count).Error)
	require.Equal(t, int64(1), count)

	// Order / Limit / Offset / Pluck / Find.
	var names []string
	require.NoError(t, gdb.Model(&ormUser{}).Order("age DESC").Limit(2).Pluck("name", &names).Error)
	require.Equal(t, []string{"carol", "alice"}, names)
	require.NoError(t, gdb.Model(&ormUser{}).Order("age").Offset(1).Limit(1).Pluck("name", &names).Error)
	require.Equal(t, []string{"alice"}, names)

	// Aggregations and GROUP BY / HAVING.
	var total int64
	require.NoError(t, gdb.Model(&ormUser{}).Select("SUM(age)").Scan(&total).Error)
	require.Equal(t, int64(90), total)
	var avg float64
	require.NoError(t, gdb.Model(&ormUser{}).Select("AVG(score)").Scan(&avg).Error)
	require.InDelta(t, (9.5+7.25+6.0)/3, avg, 0.001)
	type activeCount struct {
		Active bool
		Count  int
	}
	var rows []activeCount
	require.NoError(t, gdb.Model(&ormUser{}).Select("active, COUNT(*) as count").Group("active").Having("COUNT(*) >= ?", 1).Scan(&rows).Error)
	require.Len(t, rows, 2)

	// Distinct.
	require.NoError(t, gdb.Model(&ormUser{}).Distinct("active").Pluck("active", &names).Error)
	require.Equal(t, 2, len(names))

	// Updates: single field, multi-field, expression, and Save.
	first := users[0]
	require.NoError(t, gdb.Model(&first).Update("age", 31).Error)
	require.NoError(t, gdb.Model(&first).Updates(map[string]any{"age": 32, "score": 10.0}).Error)
	require.NoError(t, gdb.Model(&first).Update("age", gorm.Expr("age + 1")).Error)
	var got ormUser
	require.NoError(t, gdb.First(&got, first.ID).Error)
	require.Equal(t, 33, got.Age)
	require.InDelta(t, 10.0, got.Score, 0.001)

	// Delete (hard) and verify.
	require.NoError(t, gdb.Delete(&ormUser{}, first.ID).Error)
	require.ErrorIs(t, gdb.First(&got, first.ID).Error, gorm.ErrRecordNotFound)

	// Raw SQL round trip.
	var raw int
	require.NoError(t, gdb.Raw("SELECT COUNT(*) FROM orm_users WHERE active = ?", true).Scan(&raw).Error)
	require.Equal(t, 2, raw)
}

func TestGORM_AssociationsAndPreload(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.AutoMigrate(&ormUser{}, &ormProfile{}, &ormPost{}, &ormGroup{}))

	alice := ormUser{Name: "alice", Age: 30, Profile: ormProfile{City: "Shanghai"}, Posts: []ormPost{{Title: "p1", Views: 5}, {Title: "p2", Views: 3}}, Groups: []ormGroup{{Name: "g1"}, {Name: "g2"}}}
	require.NoError(t, gdb.Create(&alice).Error)
	require.NotZero(t, alice.Profile.ID)
	require.Len(t, alice.Posts, 2)
	require.NotZero(t, alice.Posts[0].ID)

	// Preload all association shapes in one query.
	var got ormUser
	require.NoError(t, gdb.Preload("Profile").Preload("Posts").Preload("Groups").First(&got, alice.ID).Error)
	require.Equal(t, "Shanghai", got.Profile.City)
	require.Len(t, got.Posts, 2)
	require.Equal(t, "p2", got.Posts[1].Title)
	require.Len(t, got.Groups, 2)
	require.Equal(t, "g2", got.Groups[1].Name)

	// Association append and delete through the association API.
	require.NoError(t, gdb.Model(&got).Association("Groups").Append(&ormGroup{Name: "g3"}))
	require.NoError(t, gdb.Model(&got).Association("Groups").Delete(&got.Groups[0]))
	require.NoError(t, gdb.Preload("Groups").First(&got, alice.ID).Error)
	require.Len(t, got.Groups, 2)
	require.Equal(t, "g3", got.Groups[1].Name)

	// Joins query across the has-one association.
	var joined ormUser
	require.NoError(t, gdb.Joins("Profile").Where("Profile.city = ?", "Shanghai").First(&joined).Error)
	require.Equal(t, alice.ID, joined.ID)

	// Count with joins.
	var count int64
	require.NoError(t, gdb.Model(&ormUser{}).Joins("Profile").Where("Profile.city = ?", "Shanghai").Count(&count).Error)
	require.Equal(t, int64(1), count)
}

func TestGORM_UpsertAndBatch(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.AutoMigrate(&ormUser{}))

	// Batch create.
	batch := []ormUser{{Name: "u1", Age: 1}, {Name: "u2", Age: 2}, {Name: "u3", Age: 3}}
	require.NoError(t, gdb.Create(&batch).Error)
	require.NotZero(t, batch[2].ID)
	var count int64
	require.NoError(t, gdb.Model(&ormUser{}).Count(&count).Error)
	require.Equal(t, int64(3), count)

	// Upsert on conflict updates the unique name row.
	upsert := ormUser{Name: "u2", Age: 20}
	require.NoError(t, gdb.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "name"}},
		DoUpdates: clause.AssignmentColumns([]string{"age"}),
	}).Create(&upsert).Error)
	require.NoError(t, gdb.Model(&ormUser{}).Where("name = ?", "u2").Pluck("age", &count).Error)
	require.Equal(t, int64(20), count)
	require.NoError(t, gdb.Model(&ormUser{}).Count(&count).Error)
	require.Equal(t, int64(3), count)

	// Do-nothing conflict leaves the original row.
	ignore := ormUser{Name: "u3", Age: 99}
	require.NoError(t, gdb.Clauses(clause.OnConflict{DoNothing: true}).Create(&ignore).Error)
	require.NoError(t, gdb.Model(&ormUser{}).Where("name = ?", "u3").Pluck("age", &count).Error)
	require.Equal(t, int64(3), count)

	// Save upserts by primary key.
	upsert.ID = batch[0].ID
	upsert.Name = "u1"
	upsert.Age = 11
	require.NoError(t, gdb.Save(&upsert).Error)
	require.NoError(t, gdb.Model(&ormUser{}).Where("id = ?", batch[0].ID).Pluck("age", &count).Error)
	require.Equal(t, int64(11), count)
}

func TestGORM_SoftDelete(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.AutoMigrate(&ormUser{}))

	require.NoError(t, gdb.Create(&ormUser{Name: "s1", Age: 1}).Error)
	require.NoError(t, gdb.Create(&ormUser{Name: "s2", Age: 2}).Error)
	require.NoError(t, gdb.Delete(&ormUser{}, "name = ?", "s1").Error)

	var count int64
	require.NoError(t, gdb.Model(&ormUser{}).Count(&count).Error)
	require.Equal(t, int64(1), count)
	require.NoError(t, gdb.Unscoped().Model(&ormUser{}).Count(&count).Error)
	require.Equal(t, int64(2), count)

	// Unscoped restore (clear deleted_at) makes the row visible again.
	require.NoError(t, gdb.Unscoped().Model(&ormUser{}).Where("name = ?", "s1").Update("deleted_at", nil).Error)
	require.NoError(t, gdb.Model(&ormUser{}).Count(&count).Error)
	require.Equal(t, int64(2), count)
}

func TestGORM_SQLBuilderSubset(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.AutoMigrate(&ormUser{}))

	// Subquery in WHERE.
	require.NoError(t, gdb.Create(&ormUser{Name: "sub1", Age: 10}).Error)
	require.NoError(t, gdb.Create(&ormUser{Name: "sub2", Age: 20}).Error)
	sub := gdb.Model(&ormUser{}).Select("MAX(age)")
	var users []ormUser
	require.NoError(t, gdb.Where("age = (?)", sub).Find(&users).Error)
	require.Len(t, users, 1)
	require.Equal(t, "sub2", users[0].Name)

	// OR conditions grouped in a single WHERE clause.
	require.NoError(t, gdb.Where("name = ? OR name = ?", "sub1", "sub2").Order("age").Find(&users).Error)
	require.Len(t, users, 2)
	require.Equal(t, "sub1", users[0].Name)

	// Raw LIKE with escaping of the parameter is GORM's job; verify the
	// driver returns the exact stored text.
	var bio string
	require.NoError(t, gdb.Create(&ormUser{Name: "esc", Bio: "100% done"}).Error)
	require.NoError(t, gdb.Model(&ormUser{}).Where("name = ?", "esc").Pluck("bio", &bio).Error)
	require.Equal(t, "100% done", bio)
	require.True(t, strings.HasPrefix(bio, "100"))
}
