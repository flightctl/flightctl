package testdb

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/domain"
	"github.com/flightctl/flightctl/internal/org"
	"github.com/flightctl/flightctl/internal/store/model"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

// WorkerDatabase reuses one migrated database for sequential specs handled by
// a single test worker. Use it only when specs leave the schema and migration
// markers unchanged. Delete resets table data and restores the migrated
// template's default organization and catalog; Cleanup drops the worker DB.
type WorkerDatabase struct {
	mu    sync.Mutex
	state *workerDatabaseState
}

type workerDatabaseState struct {
	cfg           *config.Config
	name          string
	db            *gorm.DB
	adminDB       *gorm.DB
	truncateQuery string
	tableCount    int
	clean         bool
}

// Create returns a fresh migrated template clone the first time it is called,
// then returns the same database handle until Cleanup. prefix should identify
// the suite and Ginkgo worker so each worker gets its own isolated clone.
func (w *WorkerDatabase) Create(ctx context.Context, log *logrus.Logger, prefix string, initDB InitDBFunc) (*config.Config, string, *gorm.DB, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.state == nil {
		cfg, name, db, err := CreateTestDB(ctx, log, prefix, initDB)
		if err != nil {
			return nil, "", nil, err
		}

		adminCfg := config.NewDefault()
		ApplyIntegrationConnectionOverrides(adminCfg)
		adminCfg.Database.Name = name
		adminCfg.Database.User = IntegrationPostgresAdminUser()
		adminCfg.Database.Password = IntegrationPostgresAdminPassword()
		adminDB, err := OpenMinimalAdminDB(adminCfg, log)
		if err != nil {
			_ = DeleteTestDB(ctx, log, cfg, db, name)
			return nil, "", nil, fmt.Errorf("opening worker database reset connection: %w", err)
		}

		truncateQuery, tableCount, err := workerDatabaseTruncateQuery(ctx, adminDB)
		if err != nil {
			CloseDB(adminDB)
			_ = DeleteTestDB(ctx, log, cfg, db, name)
			return nil, "", nil, fmt.Errorf("preparing worker database reset: %w", err)
		}

		cleanupCfg := config.NewDefault()
		ApplyIntegrationConnectionOverrides(cleanupCfg)
		cleanupCfg.Database.Name = name
		w.state = &workerDatabaseState{
			cfg:           cleanupCfg,
			name:          name,
			db:            db,
			adminDB:       adminDB,
			truncateQuery: truncateQuery,
			tableCount:    tableCount,
			clean:         true,
		}
	}

	if !w.state.clean {
		if err := resetWorkerDatabase(ctx, w.state.adminDB, w.state.truncateQuery, w.state.tableCount, log); err != nil {
			return nil, "", nil, fmt.Errorf("resetting worker test database %s before reuse: %w", w.state.name, err)
		}
		w.state.clean = true
	}

	cfg := config.NewDefault()
	ApplyIntegrationConnectionOverrides(cfg)
	cfg.Database.Name = w.state.name
	if w.state.db == nil {
		db, err := initDB(cfg, log)
		if err != nil {
			return nil, "", nil, fmt.Errorf("reopening worker test database %s: %w", w.state.name, err)
		}
		w.state.db = db
	}
	return cfg, w.state.name, w.state.db, nil
}

// CreateForWorker creates or reuses the database assigned to one Ginkgo worker
// in a named suite. The worker-specific prefix makes the database ownership
// clear in Postgres logs and keeps each Ginkgo process isolated.
func (w *WorkerDatabase) CreateForWorker(ctx context.Context, log *logrus.Logger, suite string, worker int, initDB InitDBFunc) (*config.Config, string, *gorm.DB, error) {
	return w.Create(ctx, log, fmt.Sprintf("%s_w%d", suite, worker), initDB)
}

// Delete resets a worker database between specs, or drops a database that was
// created with the ordinary per-spec helpers.
func (w *WorkerDatabase) Delete(ctx context.Context, log *logrus.Logger, cfg *config.Config, db *gorm.DB, dbName string) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if dbName == "" {
		CloseDB(db)
		return nil
	}
	if w.state == nil || w.state.name != dbName {
		if cfg == nil {
			return fmt.Errorf("database config is required to delete test database %s", dbName)
		}
		return DeleteTestDB(ctx, log, cfg, db, dbName)
	}

	CloseDB(w.state.db)
	w.state.db = nil
	if err := resetWorkerDatabase(ctx, w.state.adminDB, w.state.truncateQuery, w.state.tableCount, log); err != nil {
		w.state.clean = false
		return fmt.Errorf("resetting worker test database %s after spec: %w", dbName, err)
	}
	w.state.clean = true
	return nil
}

// Cleanup closes and drops this worker's database. It is safe to call when no
// worker database was created.
func (w *WorkerDatabase) Cleanup(ctx context.Context, log *logrus.Logger) error {
	w.mu.Lock()
	state := w.state
	w.state = nil
	w.mu.Unlock()

	if state == nil {
		return nil
	}
	CloseDB(state.adminDB)
	return DeleteTestDB(ctx, log, state.cfg, state.db, state.name)
}

func workerDatabaseTruncateQuery(ctx context.Context, adminDB *gorm.DB) (string, int, error) {
	var tables []struct {
		QualifiedName string `gorm:"column:qualified_name"`
	}
	if err := adminDB.WithContext(ctx).Raw(`
		SELECT format('%I.%I', schemaname, tablename) AS qualified_name
		FROM pg_tables
		WHERE schemaname = 'public' AND tablename <> 'schema_migrations'
		ORDER BY tablename
	`).Scan(&tables).Error; err != nil {
		return "", 0, fmt.Errorf("listing worker database tables: %w", err)
	}
	if len(tables) == 0 {
		return "", 0, fmt.Errorf("no application tables found in worker database")
	}

	names := make([]string, 0, len(tables))
	for _, table := range tables {
		names = append(names, table.QualifiedName)
	}
	query := "TRUNCATE TABLE " + strings.Join(names, ", ") + " RESTART IDENTITY CASCADE"
	return query, len(tables), nil
}

func resetWorkerDatabase(ctx context.Context, adminDB *gorm.DB, truncateQuery string, tableCount int, log *logrus.Logger) error {
	return adminDB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(truncateQuery).Error; err != nil {
			return fmt.Errorf("truncating worker database tables: %w", err)
		}

		defaultOrg := &model.Organization{
			ID:          org.DefaultID,
			ExternalID:  org.DefaultExternalID,
			DisplayName: org.DefaultDisplayName,
		}
		if err := tx.Create(defaultOrg).Error; err != nil {
			return fmt.Errorf("restoring default organization: %w", err)
		}

		defaultCatalogDisplayName := domain.DefaultCatalogDisplayName
		defaultCatalogSpec := model.MakeJSONField(domain.CatalogSpec{DisplayName: &defaultCatalogDisplayName})
		if err := tx.Exec(`
			INSERT INTO catalogs (org_id, name, spec, labels, annotations, created_at, updated_at)
			VALUES (?, ?, ?, '{}'::jsonb, '{}'::jsonb, NOW(), NOW())
		`, org.DefaultID, domain.DefaultCatalogName, defaultCatalogSpec).Error; err != nil {
			return fmt.Errorf("restoring default catalog: %w", err)
		}

		log.Debugf("Reset worker test DB: truncated %d tables and restored the default organization and catalog", tableCount)
		return nil
	})
}
