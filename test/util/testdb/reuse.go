package testdb

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"reflect"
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
	// maxReusedBytes is the table size above which a database is replaced instead of reset.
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
	// schemas is a gorm.Config that carries GORM's parsed model schemas and nothing else.
	schemas gorm.Config
}

// pooledDatabase is a clone of the template with reuse.sql installed.
type pooledDatabase struct {
	name string
	// admin is connected to this database.
	admin *pgx.Conn
	// connections are those of the application user.
	connections *keptConnections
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
// It applies to databases created with store.InitDBForTest and no name prefix.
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

// serves reports whether the pool can provide the database that these CreateTestDB arguments
// describe.
func (p *databasePool) serves(prefix string, initDB InitDBFunc) bool {
	return prefix == "" && reflect.ValueOf(initDB).Pointer() == reflect.ValueOf(store.InitDBForTest).Pointer()
}

// open does what store.InitDBForTest does, but on the kept connections of the named database,
// which take has returned.
func (p *databasePool) open(cfg *config.Config, log *logrus.Logger, name string) (*gorm.DB, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	db, err := store.InitDBForTestOn(cfg, log, p.inUse[name].connections.open(), p.schemas)
	if err != nil {
		return nil, err
	}
	// Copying the whole Config is the only way to share the schema cache, which is unexported.
	// The exported fields are cleared, and gorm.Open always creates new callbacks, so nothing
	// that a spec registers on its handle reaches another spec.
	p.schemas = *db.Config
	p.schemas.ClauseBuilders = nil
	p.schemas.ConnPool = nil
	p.schemas.Dialector = nil
	p.schemas.Plugins = nil
	return db, nil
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
		cfg = config.NewDefault()
		*cfg.Database = *p.cfg.Database
		cfg.Database.Name = db.name
		db.connections, err = newKeptConnections(connectionString(cfg))
		return err
	}()
	if err != nil {
		return nil, errors.Join(err, p.drop(ctx, db))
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
	return true, errors.Join(err, p.drop(ctx, db))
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

func (p *databasePool) drop(ctx context.Context, db *pooledDatabase) error {
	if db.connections != nil {
		db.connections.close()
	}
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
	p.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), poolTimeout)
	defer cancel()
	var errs []error
	for _, db := range databases {
		errs = append(errs, p.drop(ctx, db))
	}
	return errors.Join(errs...)
}
