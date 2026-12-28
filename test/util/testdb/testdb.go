// Package testdb provides shared test database utilities
package testdb

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/instrumentation/tracing"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/flightctl/flightctl/test/harness/containers"
	"github.com/flightctl/flightctl/test/integration/integrationstack"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// InitDBFunc is a function that initializes a database connection, such as store.InitDB. It gets
// options only from this package: specs open their database without the metrics server.
type InitDBFunc func(cfg *config.Config, log *logrus.Logger, opts ...store.InitOption) (*gorm.DB, error)

// CreateTestRedis returns an empty Redis server that nothing else uses until cleanup is called, so
// test processes can run in parallel. The server belongs to the integration stack; when the stack
// is not running or has no free server, it is an ephemeral container.
// Returns connection params and a cleanup function. Call cleanup in AfterSuite.
func CreateTestRedis(ctx context.Context, log *logrus.Logger) (host string, port uint, password domain.SecureString, cleanup func(), err error) {
	host, port, leasedPassword, cleanup, err := integrationstack.LeaseRedis(ctx)
	if err == nil {
		return host, port, domain.SecureString(leasedPassword), cleanup, nil
	}
	password = IntegrationRedisPassword()
	log.Warnf("Starting an ephemeral Redis container: %v", err)
	containers.ConfigureDockerHost()

	req := testcontainers.ContainerRequest{
		Image:        integrationstack.RedisImage,
		ExposedPorts: []string{"6379/tcp"},
		// Nothing is persisted: snapshots would only slow down the shutdown.
		Cmd: []string{"redis-server", "--requirepass", string(password), "--save", "", "--appendonly", "no"},
		// Waiting for the port would run a probe inside the container; the log line is as reliable.
		WaitingFor: wait.ForLog("Ready to accept connections").WithPollInterval(20 * time.Millisecond).WithStartupTimeout(60 * time.Second),
	}

	// Tests reach Redis through its published port, so the runtime's default network is enough.
	c, err := containers.GenericStart(ctx, req, false)
	if err != nil {
		return "", 0, "", nil, fmt.Errorf("starting Redis container: %w", err)
	}

	mapped, err := c.MappedPort(ctx, "6379/tcp")
	if err != nil {
		_ = c.Terminate(ctx)
		return "", 0, "", nil, fmt.Errorf("getting Redis mapped port: %w", err)
	}

	host = "127.0.0.1"
	cleanup = func() {
		// Use Background context since the original ctx may be cancelled by the time AfterSuite runs
		if err := c.Terminate(context.Background()); err != nil {
			log.Warnf("failed to terminate Redis container: %v", err)
		}
	}

	log.Infof("Started ephemeral Redis container on %s:%d", host, mapped.Int())
	return host, uint(mapped.Int()), password, cleanup, nil
}

// CreateTestDB creates a temporary test database by cloning from the migrated 'flightctl' database.
// With an empty prefix, a suite that called ReuseDatabases gets a database that an earlier spec of
// this process has used and DeleteTestDB has reset.
// IMPORTANT: Call integrationstack.EnsureRunning() in your test suite's BeforeSuite before using this.
// Returns the config, db name, gorm.DB connection, and any error.
func CreateTestDB(ctx context.Context, log *logrus.Logger, prefix string, initDB InitDBFunc) (*config.Config, string, *gorm.DB, error) {
	ctx, span := tracing.StartSpan(ctx, "flightctl/store/testutil", "CreateTestDB")
	defer span.End()

	cfg := config.NewDefault()
	ApplyIntegrationConnectionOverrides(cfg)

	p := activePool()
	if prefix != "" {
		p = nil
	}
	var dbName string
	var err error
	if p != nil {
		dbName, err = p.take(ctx)
	} else {
		dbName, err = cloneMigratedDB(ctx, cfg, log, prefix)
	}
	if err != nil {
		return nil, "", nil, err
	}
	log.Debugf("Test DB name: %s", dbName)

	// Connect as the application user for the actual test operations.
	cfg.Database.Name = dbName
	opts := []store.InitOption{store.WithoutMetricsServer()}
	if p != nil {
		opts = append(opts, p.options(dbName)...)
	}
	gormDb, err := initDB(cfg, log, opts...)
	if err != nil {
		return nil, "", nil, errors.Join(fmt.Errorf("initializing data store: %w", err),
			DeleteTestDB(context.WithoutCancel(ctx), log, cfg, nil, dbName))
	}
	if p != nil {
		p.shareSchemas(gormDb)
	}
	return cfg, dbName, gormDb, nil
}

// CreateEmptyTestDB creates a completely empty database for testing migration scenarios.
// Unlike CreateTestDB which clones from the migrated 'flightctl' template, this creates a truly
// empty database with no schema. The caller must run any needed migrations/schema setup after creation.
// IMPORTANT: Call DeleteTestDB in your test's cleanup (e.g., AfterEach or defer) to drop the database.
// Returns the config, db name, gorm.DB connection, and any error.
func CreateEmptyTestDB(ctx context.Context, log *logrus.Logger, prefix string, initDB InitDBFunc) (*config.Config, string, *gorm.DB, error) {
	cfg := config.NewDefault()
	ApplyIntegrationConnectionOverrides(cfg)
	dbName := generateRandomDBName(prefix)
	log.Debugf("Creating empty test DB: %s", dbName)

	admin, err := sharedAdminDB(cfg, log)
	if err != nil {
		return nil, "", nil, err
	}
	if err := admin.WithContext(ctx).Exec(fmt.Sprintf(`CREATE DATABASE "%s"`, dbName)).Error; err != nil {
		return nil, "", nil, fmt.Errorf("creating empty test db %s: %w", dbName, err)
	}

	// Connect to new database as admin to set up permissions and extensions
	adminDB, err := OpenMinimalAdminDB(adminConfig(cfg, dbName), log)
	if err != nil {
		return nil, "", nil, fmt.Errorf("admin connection for setup: %w", err)
	}

	// Create extensions that migrations need (app user lacks CREATE EXTENSION privilege)
	if err := adminDB.WithContext(ctx).Exec(`CREATE EXTENSION IF NOT EXISTS pg_trgm`).Error; err != nil {
		CloseDB(adminDB)
		return nil, "", nil, fmt.Errorf("creating pg_trgm extension: %w", err)
	}

	// Grant schema permissions to app user (empty databases don't inherit grants from template)
	appUser := cfg.Database.User
	grants := []string{
		fmt.Sprintf(`GRANT USAGE ON SCHEMA public TO "%s"`, appUser),
		fmt.Sprintf(`GRANT CREATE ON SCHEMA public TO "%s"`, appUser),
	}
	for _, grant := range grants {
		if err := adminDB.WithContext(ctx).Exec(grant).Error; err != nil {
			CloseDB(adminDB)
			return nil, "", nil, fmt.Errorf("granting schema permissions: %w", err)
		}
	}
	CloseDB(adminDB)

	// Connect to the new database using initDB for actual test operations
	cfg.Database.Name = dbName
	gormDb, err := initDB(cfg, log, store.WithoutMetricsServer())
	if err != nil {
		return nil, "", nil, fmt.Errorf("initializing empty test db %s: %w", dbName, err)
	}

	return cfg, dbName, gormDb, nil
}

// OpenMinimalAdminDB creates a minimal GORM connection for admin operations (CREATE/DROP DATABASE).
// Unlike store.InitDB, this does NOT register prometheus metrics server or tracing plugins,
// making it suitable for temporary throwaway connections that only run DDL statements.
// Uses postgres admin credentials from IntegrationPostgresAdminUser/Password.
func OpenMinimalAdminDB(cfg *config.Config, log *logrus.Logger) (*gorm.DB, error) {
	gormLogger := logger.New(log, logger.Config{
		LogLevel:             logger.Warn,
		ParameterizedQueries: true,
	})

	return gorm.Open(postgres.Open(connectionString(cfg)), &gorm.Config{Logger: gormLogger})
}

func connectionString(cfg *config.Config) string {
	return fmt.Sprintf("host=%s port=%d user=%s password=%s dbname=%s sslmode=disable",
		cfg.Database.Hostname,
		cfg.Database.Port,
		cfg.Database.User,
		cfg.Database.Password.Value(),
		cfg.Database.Name,
	)
}

// cloneMigratedDB returns the name of a new copy of the already-migrated 'flightctl' database.
func cloneMigratedDB(ctx context.Context, cfg *config.Config, log *logrus.Logger, prefix string) (string, error) {
	admin, err := sharedAdminDB(cfg, log)
	if err != nil {
		return "", err
	}
	dbName := generateRandomDBName(prefix)
	return dbName, createClone(ctx, admin, dbName)
}

// DeleteTestDB closes db and drops the test database, including any connections still open to it.
// In a suite that called ReuseDatabases it resets the database for a later spec if it can.
func DeleteTestDB(ctx context.Context, log *logrus.Logger, cfg *config.Config, db *gorm.DB, dbName string) error {
	CloseDB(db)

	if p := activePool(); p != nil {
		if pooled, err := p.release(ctx, dbName); pooled {
			return err
		}
	}
	admin, err := sharedAdminDB(cfg, log)
	if err != nil {
		return err
	}
	return dropDatabase(ctx, admin, dbName)
}

// CloseDB closes the database connection
func CloseDB(db *gorm.DB) {
	if db == nil {
		return
	}
	sqlDB, err := db.DB()
	if err != nil {
		return
	}
	_ = sqlDB.Close()
}

func generateRandomDBName(prefix string) string {
	if prefix == "" {
		prefix = "test"
	}
	return fmt.Sprintf("_%s_%s", prefix, strings.ReplaceAll(uuid.New().String(), "-", "_"))
}
