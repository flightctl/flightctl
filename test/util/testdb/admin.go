package testdb

import (
	"context"
	"fmt"
	"sync"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/test/integration/integrationstack"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

var (
	adminMu sync.Mutex
	adminDB *gorm.DB
)

// sharedAdminDB returns the process-wide connection of the Postgres admin user, for statements
// that create and drop databases.
func sharedAdminDB(cfg *config.Config, log *logrus.Logger) (*gorm.DB, error) {
	adminMu.Lock()
	defer adminMu.Unlock()
	if adminDB != nil {
		return adminDB, nil
	}
	db, err := OpenMinimalAdminDB(adminConfig(cfg, "postgres"), log)
	if err != nil {
		return nil, fmt.Errorf("admin connection: %w", err)
	}
	adminDB = db
	return adminDB, nil
}

// adminConfig returns a config for connecting to database on cfg's server as the Postgres admin.
func adminConfig(cfg *config.Config, database string) *config.Config {
	adminCfg := config.NewDefault()
	adminCfg.Database.Hostname = cfg.Database.Hostname
	adminCfg.Database.Port = cfg.Database.Port
	adminCfg.Database.Name = database
	adminCfg.Database.User = IntegrationPostgresAdminUser()
	adminCfg.Database.Password = IntegrationPostgresAdminPassword()
	return adminCfg
}

// createClone copies the migrated 'flightctl' database.
func createClone(ctx context.Context, admin *gorm.DB, dbName string) error {
	// The shared stack lock keeps a concurrent migration or Stop from replacing the template
	// while it is copied. Other clones may run at the same time.
	return integrationstack.WithStackSharedLock(func() error {
		// Copying files is cheaper here than the default of writing every page to the WAL, and it
		// keeps the relation cache file that integrationstack prepares in the template.
		err := admin.WithContext(ctx).Exec(fmt.Sprintf(`CREATE DATABASE "%s" TEMPLATE flightctl STRATEGY FILE_COPY`, dbName)).Error
		if err != nil {
			return fmt.Errorf("creating test db %s: %w", dbName, err)
		}
		return nil
	})
}

// dropDatabase drops a test database together with any connection a spec left open.
func dropDatabase(ctx context.Context, admin *gorm.DB, dbName string) error {
	return integrationstack.WithStackSharedLock(func() error {
		err := admin.WithContext(ctx).Exec(fmt.Sprintf(`DROP DATABASE IF EXISTS "%s" WITH (FORCE)`, dbName)).Error
		if err != nil {
			return fmt.Errorf("dropping test db %s: %w", dbName, err)
		}
		return nil
	})
}
