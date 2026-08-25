package orm_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// TestGORM_AssociationAPIAndPreloadConds covers the Association API
// (Append/Count/Replace/Clear/Find) plus conditional and ordered Preload.
func TestGORM_AssociationAPIAndPreloadConds(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.AutoMigrate(&ormUser{}, &ormProfile{}, &ormPost{}, &ormGroup{}))

	alice := ormUser{Name: "alice", Age: 30}
	require.NoError(t, gdb.Create(&alice).Error)
	bob := ormUser{Name: "bob", Age: 25}
	require.NoError(t, gdb.Create(&bob).Error)
	require.NoError(t, gdb.Create(&ormProfile{UserID: alice.ID, City: "shanghai"}).Error)
	require.NoError(t, gdb.Create(&[]ormPost{
		{UserID: alice.ID, Title: "post-1", Views: 10},
		{UserID: alice.ID, Title: "post-2", Views: 20},
		{UserID: bob.ID, Title: "post-3", Views: 30},
	}).Error)
	g1 := ormGroup{Name: "g1"}
	g2 := ormGroup{Name: "g2"}
	g3 := ormGroup{Name: "g3"}
	require.NoError(t, gdb.Create(&g1).Error)
	require.NoError(t, gdb.Create(&g2).Error)
	require.NoError(t, gdb.Create(&g3).Error)

	// many2many append + count.
	require.NoError(t, gdb.Model(&alice).Association("Groups").Append(&g1, &g2))
	require.NoError(t, gdb.Model(&bob).Association("Groups").Append(&g2, &g3))
	require.Equal(t, int64(2), gdb.Model(&alice).Association("Groups").Count())

	// Preload loads has-one, has-many and many2many in separate queries.
	var loaded ormUser
	require.NoError(t, gdb.Preload("Profile").Preload("Posts").Preload("Groups").
		First(&loaded, alice.ID).Error)
	require.Equal(t, "shanghai", loaded.Profile.City)
	require.Len(t, loaded.Posts, 2)
	require.Len(t, loaded.Groups, 2)

	// Conditional Preload applies a WHERE to the association query only.
	require.NoError(t, gdb.Preload("Posts", "views >= ?", 20).First(&loaded, alice.ID).Error)
	require.Len(t, loaded.Posts, 1)
	require.Equal(t, "post-2", loaded.Posts[0].Title)

	// Preload with a function can add ordering to the association query.
	require.NoError(t, gdb.Preload("Groups", func(db *gorm.DB) *gorm.DB {
		return db.Order("orm_groups.name DESC")
	}).First(&loaded, alice.ID).Error)
	require.Equal(t, []string{"g2", "g1"}, []string{loaded.Groups[0].Name, loaded.Groups[1].Name})

	// Replace swaps the full set of related records.
	require.NoError(t, gdb.Model(&alice).Association("Groups").Replace(&g3))
	require.Equal(t, int64(1), gdb.Model(&alice).Association("Groups").Count())

	// Association.Find loads the related records into a slice.
	var groups []ormGroup
	require.NoError(t, gdb.Model(&bob).Association("Groups").Find(&groups))
	require.Len(t, groups, 2)

	// Clear removes every related record from the join table.
	require.NoError(t, gdb.Model(&alice).Association("Groups").Clear())
	require.Equal(t, int64(0), gdb.Model(&alice).Association("Groups").Count())
}

// TestGORM_JoinsAndDryRun covers explicit JOINs (which exercise the
// planner's hash-join path) and DryRun sessions that build SQL without
// executing it.
func TestGORM_JoinsAndDryRun(t *testing.T) {
	gdb := openGORM(t)
	require.NoError(t, gdb.AutoMigrate(&ormUser{}, &ormProfile{}))
	u1 := ormUser{Name: "u1", Age: 1}
	u2 := ormUser{Name: "u2", Age: 2}
	require.NoError(t, gdb.Create(&u1).Error)
	require.NoError(t, gdb.Create(&u2).Error)
	require.NoError(t, gdb.Create(&ormProfile{UserID: u1.ID, City: "shanghai"}).Error)
	require.NoError(t, gdb.Create(&ormProfile{UserID: u2.ID, City: "beijing"}).Error)

	// Inner join through the association table: users with a profile.
	var rows []struct {
		Name string
		City string
	}
	require.NoError(t, gdb.Model(&ormUser{}).
		Joins("JOIN orm_profiles ON orm_profiles.user_id = orm_users.id").
		Where("orm_users.age > ?", 0).
		Order("orm_users.id").
		Select("orm_users.name AS name", "orm_profiles.city AS city").
		Scan(&rows).Error)
	require.Equal(t, []struct{ Name, City string }{{"u1", "shanghai"}, {"u2", "beijing"}}, rows)

	// LEFT JOIN keeps users without a matching profile.
	require.NoError(t, gdb.Create(&ormUser{Name: "u3", Age: 3}).Error)
	var count int64
	require.NoError(t, gdb.Model(&ormUser{}).
		Joins("LEFT JOIN orm_profiles ON orm_profiles.user_id = orm_users.id").
		Where("orm_profiles.id IS NULL").
		Count(&count).Error)
	require.Equal(t, int64(1), count)

	// DryRun produces the SQL without touching the database.
	dry := gdb.Session(&gorm.Session{DryRun: true}).Model(&ormUser{}).
		Where("name = ?", "u1").Find(&[]ormUser{})
	require.NoError(t, dry.Error)
	require.NotEmpty(t, dry.Statement.SQL.String())
	require.Contains(t, dry.Statement.SQL.String(), "SELECT")
}
