package migration

import (
	"context"
	"fmt"
	"time"

	"github.com/flightctl/flightctl/internal/store/schema"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

const (
	migrationLockNamespace int32 = 0x4643_4d47 // FCMG
	migrationLockID        int32 = 1
	migrationLockPoll            = time.Second
)

// largeTable is a table, with the tables that depend on it, that is too large
// to be changed while it is locked.
type largeTable struct {
	name   string
	change func(change *schema.Change) error
}

// largeTables are changed in this order.
var largeTables []largeTable

// migrateLargeTables changes the large tables while the previous version uses
// them. After an interruption, the next run continues with the remaining rows.
func migrateLargeTables(ctx context.Context, db *gorm.DB, log logrus.FieldLogger) error {
	change := schema.ChangeOnline(db.WithContext(ctx), log, schema.DefaultLockPolicy)
	for _, table := range largeTables {
		start := time.Now()
		if err := table.change(change); err != nil {
			return fmt.Errorf("migrate %s: %w", table.name, err)
		}
		log.Infof("Migrated %s in %s", table.name, time.Since(start).Round(time.Millisecond))
	}
	return nil
}

// withMigrationLock runs migrate on a connection that holds the lock of the
// migration, and waits if another process holds it.
func withMigrationLock(ctx context.Context, db *gorm.DB, log logrus.FieldLogger, migrate func(conn *gorm.DB) error) error {
	return db.WithContext(ctx).Connection(func(conn *gorm.DB) error {
		conn = conn.Session(&gorm.Session{NewDB: true})
		// Waiting inside pg_advisory_lock would keep a snapshot open, and the
		// concurrent creation of an index waits for all older snapshots.
		for waiting := false; ; waiting = true {
			var locked bool
			if err := conn.Raw(`SELECT pg_try_advisory_lock(?, ?)`, migrationLockNamespace, migrationLockID).Scan(&locked).Error; err != nil {
				return fmt.Errorf("acquire migration lock: %w", err)
			}
			if locked {
				break
			}
			if !waiting {
				log.Info("Another database migration is running, waiting until it has finished")
			}
			select {
			case <-ctx.Done():
				return fmt.Errorf("wait for another database migration: %w", context.Cause(ctx))
			case <-time.After(migrationLockPoll):
			}
		}
		defer func() {
			unlock := conn.WithContext(context.WithoutCancel(ctx))
			if err := unlock.Exec(`SELECT pg_advisory_unlock(?, ?)`, migrationLockNamespace, migrationLockID).Error; err != nil {
				log.WithError(err).Warn("Could not release the migration lock before the connection is closed")
			}
		}()
		return migrate(conn)
	})
}
