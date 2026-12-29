package testdb

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/internal/store"
	"github.com/jackc/pgx/v5"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

const (
	// poolTimeout bounds creating, resetting or dropping one database.
	poolTimeout = time.Minute
	// sessionExitTimeout is how long release waits for the server to finish closing the
	// connections a spec has closed.
	sessionExitTimeout = 250 * time.Millisecond
	// maxReusedBytes is how far a database's total relation size may grow past the template's
	// before it is replaced instead of reset.
	maxReusedBytes = 8 << 20
)

//go:embed reuse.sql
var reuseSQL string

var errPoolClosed = errors.New("test database pool is closed")

// databasePool keeps the databases of one test process for later specs. Creating and dropping a
// database, and the cold caches of a new one, cost more than most specs do themselves.
type databasePool struct {
	cfg   *config.Config
	admin *gorm.DB
	log   *logrus.Logger

	mu     sync.Mutex
	idle   []*pooledDatabase
	inUse  map[string]*pooledDatabase
	closed bool
	// schemas shares GORM's parsed model schemas between the handles of all specs.
	schemas store.InitOption
	// failed drops are retried by close.
	failed []*pooledDatabase
}

// pooledDatabase is a clone of the template with reuse.sql installed.
type pooledDatabase struct {
	name string
	// admin is connected to this database.
	admin *pgx.Conn
	// connections are those of the application user.
	connections keptConnections
}

var (
	poolMu sync.Mutex
	pool   *databasePool
)

func activePool() *databasePool {
	poolMu.Lock()
	defer poolMu.Unlock()
	return pool
}

// ReuseDatabases makes CreateTestDB and DeleteTestDB reuse databases between the specs of this
// process until the returned function is called. DeleteTestDB returns the rows and sequences to
// their state in the migrated template. It drops the database instead, as it does without
// ReuseDatabases, when the spec changed the schema, left a connection open or wrote a lot of data.
//
// It applies to databases created without a name prefix.
//
// Do not use it in suites that treat the database as a whole, such as dump and restore tests.
//
// Call it from BeforeSuite, after integrationstack.EnsureRunning:
//
//	DeferCleanup(testdb.ReuseDatabases())
func ReuseDatabases() func() error {
	cfg := config.NewDefault()
	// Only Postgres is needed, not Alertmanager.
	cfg.Alertmanager = nil
	ApplyIntegrationConnectionOverrides(cfg)
	log := logrus.StandardLogger()
	admin, err := sharedAdminDB(cfg, log)
	if err != nil {
		return func() error { return err }
	}
	p := &databasePool{cfg: cfg, admin: admin, log: log, inUse: map[string]*pooledDatabase{}}
	poolMu.Lock()
	pool = p
	poolMu.Unlock()
	return p.close
}

// options makes initDB use the kept connections of the named database, which take has returned.
func (p *databasePool) options(name string) []store.InitOption {
	p.mu.Lock()
	defer p.mu.Unlock()
	opts := []store.InitOption{store.WithConnect(p.inUse[name].connections.open)}
	if p.schemas != nil {
		opts = append(opts, p.schemas)
	}
	return opts
}

// shareSchemas makes the databases opened after db parse only the models that are new to them.
func (p *databasePool) shareSchemas(db *gorm.DB) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.schemas == nil {
		p.schemas = store.WithSchemasOf(db)
	}
}

// take returns the name of a database whose content equals the migrated template.
func (p *databasePool) take(ctx context.Context) (string, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return "", errPoolClosed
	}
	if n := len(p.idle); n > 0 {
		db := p.idle[n-1]
		p.idle = p.idle[:n-1]
		p.inUse[db.name] = db
		p.mu.Unlock()
		return db.name, nil
	}
	p.mu.Unlock()

	db, err := p.create(ctx)
	if err != nil {
		return "", err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inUse[db.name] = db
	return db.name, nil
}

func (p *databasePool) create(ctx context.Context) (*pooledDatabase, error) {
	ctx, cancel := context.WithTimeout(ctx, poolTimeout)
	defer cancel()
	db := &pooledDatabase{name: generateRandomDBName("")}
	if err := createClone(ctx, p.admin, db.name); err != nil {
		return nil, err
	}
	err := func() error {
		cfg := adminConfig(p.cfg, db.name)
		conn, err := pgx.Connect(ctx, connectionString(cfg))
		if err != nil {
			return fmt.Errorf("admin connection to %s: %w", db.name, err)
		}
		db.admin = conn
		if _, err := conn.Exec(ctx, reuseSQL); err != nil {
			return fmt.Errorf("preparing %s for reuse: %w", db.name, err)
		}
		// Required by testdb.reset, see reuse.sql.
		if _, err := conn.Exec(ctx, `SET session_replication_role = replica`); err != nil {
			return fmt.Errorf("preparing %s for reuse: %w", db.name, err)
		}
		return nil
	}()
	if err != nil {
		return nil, errors.Join(err, p.dropAndRemember(ctx, db))
	}
	return db, nil
}

// release resets the named database for another spec, or drops it. It returns false when the
// database does not belong to the pool.
func (p *databasePool) release(ctx context.Context, name string) (bool, error) {
	p.mu.Lock()
	db := p.inUse[name]
	delete(p.inUse, name)
	closed := p.closed
	p.mu.Unlock()
	if db == nil {
		return false, nil
	}

	ctx, cancel := context.WithTimeout(ctx, poolTimeout)
	defer cancel()
	reason, err := db.reset(ctx)
	if err == nil && reason == "" && !closed {
		p.mu.Lock()
		p.idle = append(p.idle, db)
		p.mu.Unlock()
		return true, nil
	}
	if err != nil {
		err = fmt.Errorf("resetting test db %s: %w", name, err)
	}
	p.log.Debugf("Dropping test db %s: %s", name, reason)
	return true, errors.Join(err, p.dropAndRemember(ctx, db))
}

// reset returns the reason the database cannot be reused, or an empty string.
func (db *pooledDatabase) reset(ctx context.Context) (string, error) {
	// Something that still holds a connection could write into the next spec's data.
	kept := db.connections.endLease()
	deadline := time.Now().Add(sessionExitTimeout)
	for {
		var sessions int
		err := db.admin.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid() AND pid <> ALL ($1::bigint[])`, kept).Scan(&sessions)
		if err != nil {
			return "", err
		}
		if sessions == 0 {
			break
		}
		if time.Now().After(deadline) {
			return fmt.Sprintf("%d open connections", sessions), nil
		}
		time.Sleep(time.Millisecond)
	}

	var reason *string
	if err := db.admin.QueryRow(ctx, `SELECT testdb.reset($1)`, maxReusedBytes).Scan(&reason); err != nil {
		return "", err
	}
	if reason != nil {
		return *reason, nil
	}
	return "", nil
}

// dropAndRemember drops db and remembers it for a retry at teardown if the drop fails.
func (p *databasePool) dropAndRemember(ctx context.Context, db *pooledDatabase) error {
	err := p.drop(ctx, db)
	if err != nil {
		p.mu.Lock()
		p.failed = append(p.failed, db)
		p.mu.Unlock()
	}
	return err
}

func (p *databasePool) drop(ctx context.Context, db *pooledDatabase) error {
	// The reset may have used up its deadline. Cleanup gets its own so an expired or cancelled
	// caller context cannot leave the database behind.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), poolTimeout)
	defer cancel()
	db.connections.close()
	if db.admin != nil {
		// The database is dropped with FORCE, so a failed close changes nothing.
		_ = db.admin.Close(ctx)
	}
	return dropDatabase(ctx, p.admin, db.name)
}

// close drops all databases of the pool, including those a spec did not return.
func (p *databasePool) close() error {
	poolMu.Lock()
	if pool == p {
		pool = nil
	}
	poolMu.Unlock()

	p.mu.Lock()
	p.closed = true
	databases := p.idle
	p.idle = nil
	for name, db := range p.inUse {
		databases = append(databases, db)
		delete(p.inUse, name)
	}
	failed := p.failed
	p.failed = nil
	p.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), poolTimeout)
	defer cancel()
	var errs []error
	for _, db := range failed {
		if err := p.drop(ctx, db); err != nil {
			errs = append(errs, err)
			p.mu.Lock()
			p.failed = append(p.failed, db)
			p.mu.Unlock()
		}
	}
	for _, db := range databases {
		errs = append(errs, p.drop(ctx, db))
	}
	return errors.Join(errs...)
}
