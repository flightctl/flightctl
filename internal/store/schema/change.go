package schema

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

const (
	fillBatchSize  = 500
	fillPageRange  = 64
	lockedRowPause = 100 * time.Millisecond
)

// LockPolicy says how a change of a table in use waits for locks.
type LockPolicy struct {
	Timeout     time.Duration // of one attempt to lock a table; writers wait behind it
	MinPause    time.Duration // between two attempts
	MaxPause    time.Duration
	GiveUpAfter time.Duration
}

// DefaultLockPolicy keeps the pauses for writers below the usual request timeouts.
var DefaultLockPolicy = LockPolicy{
	Timeout:     2 * time.Second,
	MinPause:    time.Second,
	MaxPause:    10 * time.Second,
	GiveUpAfter: 5 * time.Minute,
}

// Change changes the schema of tables and fills their UIDs. Every step can run
// again after it has succeeded or was interrupted.
type Change struct {
	db     *gorm.DB
	online bool
	log    logrus.FieldLogger
	locks  LockPolicy
}

// ChangeInTransaction runs all steps in tx, which locks the tables until it ends.
func ChangeInTransaction(tx *gorm.DB) *Change {
	return &Change{db: tx}
}

// ChangeOnline runs each step in short transactions, so that other processes
// can use the tables meanwhile. It must not run in a transaction.
func ChangeOnline(db *gorm.DB, log logrus.FieldLogger, locks LockPolicy) *Change {
	return &Change{db: db, online: true, log: log, locks: locks}
}

// DB returns the connection for queries about the schema.
func (c *Change) DB() *gorm.DB { return c.db }

// FillIdentity gives each row without a UID a random one.
func (c *Change) FillIdentity(table string) error {
	if complete, err := c.hasRequiredValue(table, "uid"); err != nil || complete {
		return err
	}
	if !c.online {
		return c.db.Exec("UPDATE " + table + " SET uid = gen_random_uuid() WHERE uid IS NULL").Error
	}
	// FOR UPDATE also waits for transactions that have read the row to refer to it.
	return c.fill(rowFill{table: table, column: "uid", value: "gen_random_uuid()", condition: "r.uid IS NULL", lock: "FOR UPDATE OF r SKIP LOCKED"})
}

// FillReference sets the UID in all rows that have the name of an existing object but no UID.
func (c *Change) FillReference(reference Reference) error {
	if complete, err := c.hasRequiredValue(reference.Table, reference.Column); err != nil || complete {
		return err
	}
	if !c.online {
		return FillReference(c.db, reference)
	}
	for _, target := range reference.Targets {
		if err := c.fill(rowFill{
			table:  reference.Table,
			column: reference.Column,
			value:  "o.uid",
			join:   "JOIN " + target.Table + " o ON o.org_id = r." + reference.orgColumn() + " AND o.name = " + target.Name("r"),
			// Without a UID of the object, the row could not be finished.
			condition: "r." + reference.Column + " IS NULL AND o.uid IS NOT NULL",
			lock:      "FOR UPDATE OF r SKIP LOCKED FOR KEY SHARE OF o SKIP LOCKED",
		}); err != nil {
			return err
		}
	}
	return nil
}

// EnsureIndex creates an index, and replaces an invalid one.
func (c *Change) EnsureIndex(index Index) error {
	if !c.online {
		return EnsureIndex(c.db, index, false)
	}
	return c.repeat("create index "+index.Name, func() error { return EnsureIndex(c.db, index, true) })
}

// EnsureForeignKey adds a foreign key and checks the existing rows, unless
// NotValid is set.
func (c *Change) EnsureForeignKey(key ForeignKey) error {
	if !c.online {
		return EnsureForeignKey(c.db, key)
	}
	unchecked := key
	unchecked.NotValid = true
	if err := c.shortTransaction("add foreign key "+key.Name, func(tx *gorm.DB) error { return EnsureForeignKey(tx, unchecked) }); err != nil {
		return err
	}
	return EnsureForeignKey(c.db, key)
}

// RequireValue makes a column NOT NULL. All rows must have a value.
func (c *Change) RequireValue(table, column string) error {
	if required, err := c.hasRequiredValue(table, column); err != nil || required {
		return err
	}
	setNotNull := "ALTER TABLE " + table + " ALTER COLUMN " + column + " SET NOT NULL"
	if !c.online {
		return c.db.Exec(setNotNull).Error
	}
	// With a validated check, SET NOT NULL does not read the table while it is locked.
	check := table + "_" + column + "_present"
	what := "require " + table + "." + column
	if err := c.shortTransaction(what, func(tx *gorm.DB) error {
		return tx.Exec("ALTER TABLE " + table + " DROP CONSTRAINT IF EXISTS " + check +
			", ADD CONSTRAINT " + check + " CHECK (" + column + " IS NOT NULL) NOT VALID").Error
	}); err != nil {
		return err
	}
	if err := c.db.Exec("ALTER TABLE " + table + " VALIDATE CONSTRAINT " + check).Error; err != nil {
		return err
	}
	return c.shortTransaction(what, func(tx *gorm.DB) error {
		if err := tx.Exec(setNotNull).Error; err != nil {
			return err
		}
		return tx.Exec("ALTER TABLE " + table + " DROP CONSTRAINT " + check).Error
	})
}

func (c *Change) hasRequiredValue(table, column string) (bool, error) {
	var required bool
	err := c.db.Raw("SELECT attnotnull FROM pg_attribute WHERE attrelid = to_regclass(?) AND attname = ?", table, column).Scan(&required).Error
	return required, err
}

// WithLockedTables runs change in one transaction that locks the tables in this
// order. It must only contain statements that do not read whole tables.
func (c *Change) WithLockedTables(tables []string, change func(tx *gorm.DB) error) error {
	if !c.online {
		return change(c.db)
	}
	names := strings.Join(tables, ", ")
	return c.shortTransaction("change "+names, func(tx *gorm.DB) error {
		if err := tx.Exec("LOCK TABLE " + names + " IN ACCESS EXCLUSIVE MODE").Error; err != nil {
			return err
		}
		return change(tx)
	})
}

// shortTransaction repeats a transaction until it gets all its locks in time.
func (c *Change) shortTransaction(what string, change func(tx *gorm.DB) error) error {
	return c.repeat(what, func() error {
		return c.db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(fmt.Sprintf("SET LOCAL lock_timeout = %d", c.locks.Timeout.Milliseconds())).Error; err != nil {
				return err
			}
			return change(tx)
		})
	})
}

func (c *Change) repeat(what string, attempt func() error) error {
	start := time.Now()
	for {
		err := attempt()
		if err == nil || !isLockConflict(err) {
			return err
		}
		if time.Since(start) >= c.locks.GiveUpAfter {
			return c.gaveUp(what, err)
		}
		pause := c.locks.MinPause + rand.N(c.locks.MaxPause-c.locks.MinPause+1) //nolint:gosec
		c.log.WithError(err).Infof("Could not %s because of other transactions, next attempt in %s", what, pause.Round(time.Millisecond))
		if err := c.sleep(pause); err != nil {
			return err
		}
	}
}

func (c *Change) gaveUp(what string, err error) error {
	return fmt.Errorf("could not %s within %s because of other transactions; the finished steps are kept and a new run of the migration continues: %w", what, c.locks.GiveUpAfter, err)
}

func (c *Change) sleep(duration time.Duration) error {
	ctx := c.db.Statement.Context
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-time.After(duration):
		return nil
	}
}

func isLockConflict(err error) bool {
	const lockNotAvailable, deadlockDetected = "55P03", "40P01"
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == lockNotAvailable || pgErr.Code == deadlockDetected)
}

// rowFill sets a column in the rows r of a table that match a condition.
type rowFill struct {
	table, column, value  string
	join, condition, lock string
}

var errRowsLocked = errors.New("rows are locked")

// fill goes through the table until no row matches. It never waits for a row
// while it has locked others, so it cannot cause a deadlock.
func (c *Change) fill(fill rowFill) error {
	filled, lastProgress := int64(0), time.Now()
	for {
		var remaining bool
		if err := c.db.Raw("SELECT EXISTS (SELECT 1 FROM " + fill.table + " r " + fill.join + " WHERE " + fill.condition + ")").Scan(&remaining).Error; err != nil {
			return err
		}
		if !remaining {
			if filled > 0 {
				c.log.Infof("Filled %s.%s in %d rows", fill.table, fill.column, filled)
			}
			return nil
		}
		number, err := c.fillOnce(fill)
		if err != nil {
			return err
		}
		if number > 0 {
			filled, lastProgress = filled+number, time.Now()
			continue
		}
		if time.Since(lastProgress) >= c.locks.GiveUpAfter {
			return c.gaveUp("fill "+fill.table+"."+fill.column, errRowsLocked)
		}
		if err := c.sleep(lockedRowPause); err != nil {
			return err
		}
	}
}

// fillOnce goes once through the pages of the table. Each batch is one
// statement and reads only a few pages, however large the table is.
func (c *Change) fillOnce(fill rowFill) (int64, error) {
	var pages int64
	if err := c.db.Raw("SELECT pg_relation_size(to_regclass(?)) / current_setting('block_size')::bigint", fill.table).Scan(&pages).Error; err != nil {
		return 0, err
	}
	filled := int64(0)
	for first := int64(0); first < pages; {
		result := c.db.Exec(fmt.Sprintf(`
			WITH batch AS (
				SELECT r.ctid AS position, %[1]s AS value FROM %[2]s r %[3]s
				WHERE r.ctid >= '(%[4]d,0)' AND r.ctid < '(%[5]d,0)' AND %[6]s
				LIMIT %[7]d %[8]s
			)
			UPDATE %[2]s t SET %[9]s = batch.value FROM batch WHERE t.ctid = batch.position`,
			fill.value, fill.table, fill.join, first, first+fillPageRange, fill.condition, fillBatchSize, fill.lock, fill.column))
		if result.Error != nil {
			return filled, result.Error
		}
		filled += result.RowsAffected
		if result.RowsAffected < fillBatchSize {
			first += fillPageRange
		}
	}
	return filled, nil
}
