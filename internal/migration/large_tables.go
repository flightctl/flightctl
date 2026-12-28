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
// to be changed while it is locked, or that refers to such a table.
type largeTable struct {
	name       string
	names      *schema.Index       // keeps the names unique without the primary key
	references []schema.Reference  // triggers fill them from the first step on
	keys       []schema.ForeignKey // of references that can lose their object before change
	change     func(change *schema.Change) error
}

// largeTables are changed in this order.
var largeTables = []largeTable{devices, certificateSigningRequests, enrollmentApprovalPolicies, enrollmentRequests, dependencyRefs, deltaPrepares, events}

// prepareLargeTables creates the indexes that AutoMigrate would otherwise
// create while the tables are locked.
func prepareLargeTables(ctx context.Context, db *gorm.DB, log logrus.FieldLogger) error {
	db = db.WithContext(ctx)
	change := schema.ChangeOnline(db, log, schema.DefaultLockPolicy)
	for _, table := range largeTables {
		if table.names == nil || !db.Migrator().HasTable(table.name) {
			continue
		}
		if err := change.EnsureIndex(*table.names); err != nil {
			return fmt.Errorf("prepare %s: %w", table.name, err)
		}
	}
	return nil
}

// linkLargeTables fills the UIDs of references in new rows. It completely
// changes tables without rows.
func linkLargeTables(tx *gorm.DB) error {
	for _, table := range largeTables {
		identified, err := schema.HasPrimaryKey(tx, table.name, "uid")
		if err != nil {
			return err
		}
		for _, key := range table.keys {
			key.NotValid = true
			if err := schema.EnsureForeignKey(tx, key); err != nil {
				return fmt.Errorf("add foreign key %s: %w", key.Name, err)
			}
		}
		for _, reference := range table.references {
			reference.Required = reference.Required && identified // old rows have no UID yet
			if err := schema.EnsureReferenceTrigger(tx, reference); err != nil {
				return fmt.Errorf("link %s.%s: %w", reference.Table, reference.Column, err)
			}
		}
		empty, err := schema.TableIsEmpty(tx, table.name)
		if err != nil {
			return err
		}
		if !empty {
			continue
		}
		if err := table.change(schema.ChangeInTransaction(tx)); err != nil {
			return fmt.Errorf("migrate %s: %w", table.name, err)
		}
	}
	return nil
}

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

// identifyByUID gives each row of the first table a UID. replaceKey then makes
// it the primary key while all tables are locked.
func identifyByUID(change *schema.Change, tables []string, replaceKey func(tx *gorm.DB) error) error {
	table := tables[0]
	if err := change.FillIdentity(table); err != nil {
		return err
	}
	if err := change.RequireValue(table, "uid"); err != nil {
		return err
	}
	identified, err := schema.HasPrimaryKey(change.DB(), table, "uid")
	if err != nil || identified {
		return err
	}
	if err := change.EnsureIndex(schema.Index{Name: table + "_uid_uq", Table: table, Columns: []string{"uid"}, Unique: true}); err != nil {
		return err
	}
	return change.WithLockedTables(tables, replaceKey)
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
