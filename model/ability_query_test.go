package model

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func TestModelConfiguredForGroupsDatabaseMatrix(t *testing.T) {
	for _, dialect := range []string{"sqlite", "mysql", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case "sqlite":
				driver = sqlite.Open(filepath.Join(t.TempDir(), "ability-query.db"))
			case "mysql":
				dsn := os.Getenv("TEST_MYSQL_DSN")
				if dsn == "" {
					t.Skip("TEST_MYSQL_DSN is not configured")
				}
				driver = mysql.Open(dsn)
			case "postgres":
				dsn := os.Getenv("TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("TEST_POSTGRES_DSN is not configured")
				}
				driver = postgres.Open(dsn)
			}

			db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: "ability_query_test_"}})
			require.NoError(t, err)
			sqlDB, err := db.DB()
			require.NoError(t, err)
			previousDB := DB
			DB = db
			t.Cleanup(func() {
				require.NoError(t, db.Migrator().DropTable(&Ability{}))
				DB = previousDB
				require.NoError(t, sqlDB.Close())
			})
			require.NoError(t, db.AutoMigrate(&Ability{}))

			var version string
			query := "SELECT version()"
			if dialect == "sqlite" {
				query = "SELECT sqlite_version()"
			}
			require.NoError(t, db.Raw(query).Scan(&version).Error)
			t.Logf("database version: %s", version)

			require.NoError(t, db.Create(&[]Ability{
				{Group: "default", Model: "configured-disabled", ChannelId: 1, Enabled: false},
				{Group: "private", Model: "private-model", ChannelId: 2, Enabled: true},
			}).Error)

			configured, err := IsModelConfiguredForGroups([]string{"default"}, "configured-disabled")
			require.NoError(t, err)
			assert.True(t, configured, "a configured model remains distinguishable when its channel is unavailable")

			configured, err = IsModelConfiguredForGroups([]string{"default"}, "private-model")
			require.NoError(t, err)
			assert.False(t, configured, "configuration in an unauthorized group must not be disclosed")

			configured, err = IsModelConfiguredForGroups([]string{"default", "private"}, "private-model")
			require.NoError(t, err)
			assert.True(t, configured, "Auto Group checks only the authorized candidate groups passed by the caller")

			configured, err = IsModelConfiguredForGroups(nil, "private-model")
			require.NoError(t, err)
			assert.False(t, configured)

			configured, err = IsModelConfiguredForGroups([]string{"default"}, "query-failure")
			require.NoError(t, err)
			assert.False(t, configured)
		})
	}
}
