package testdb

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/flightctl/flightctl/internal/config"
	"github.com/flightctl/flightctl/test/integration/integrationstack"
	"github.com/sirupsen/logrus"
	"gorm.io/gorm"
)

const (
	// cloneTimeout bounds one background CREATE or DROP DATABASE.
	cloneTimeout = time.Minute
	// spareClones is the number of clones a process keeps ready or in preparation. Keep this
	// small: preparing clones is background work on the developer's machine.
	spareClones = 1
	// dropWorkers is the number of databases one process drops at the same time.
	dropWorkers = 1
	// maxPendingDrops bounds how many finished databases may wait for a drop worker. Once it is
	// reached, DeleteTestDB waits.
	maxPendingDrops = 4
)

var (
	adminMu sync.Mutex
	adminDB *gorm.DB
)

// sharedAdminDB returns the process-wide connection pool of the Postgres admin user, for
// statements that create and drop databases. Its logger is silent because clones are also
// created and dropped by background goroutines; writing to a test's captured stdout/stderr
// from those goroutines can kill the test process when Ginkgo rotates its output capture.
func sharedAdminDB(cfg *config.Config, _ *logrus.Logger) (*gorm.DB, error) {
	adminMu.Lock()
	defer adminMu.Unlock()
	if adminDB != nil {
		return adminDB, nil
	}
	silent := logrus.New()
	silent.SetOutput(io.Discard)
	db, err := OpenMinimalAdminDB(adminConfig(cfg, "postgres"), silent)
	if err != nil {
		return nil, fmt.Errorf("admin connection: %w", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("admin connection: %w", err)
	}
	sqlDB.SetMaxIdleConns(spareClones + dropWorkers)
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

var errClonePoolClosed = errors.New("test database clone pool is closed")

// clonePool creates databases while earlier specs are running and drops finished ones in the
// background. Every database is handed out once and never reused.
type clonePool struct {
	admin *gorm.DB

	drops   chan string
	workers sync.WaitGroup

	mu     sync.Mutex
	spares []*pendingClone // oldest first; never empty while the pool is active
	errs   []error
	closed bool

	// dropMu keeps a sender from racing close on the drops channel.
	dropMu      sync.RWMutex
	dropsClosed bool

	closeOnce sync.Once
	closeErr  error
}

type pendingClone struct {
	name string
	done chan struct{}
	err  error
}

var (
	poolMu sync.Mutex
	pool   *clonePool
)

func activePool() *clonePool {
	poolMu.Lock()
	defer poolMu.Unlock()
	return pool
}

// UseBackgroundClones makes CreateTestDB and DeleteTestDB prepare and drop databases in the
// background until the returned function is called. That function waits for the outstanding work,
// removes the unused clones and returns any error from the background. Call it from BeforeSuite,
// after integrationstack.EnsureRunning:
//
//	DeferCleanup(testdb.UseBackgroundClones())
func UseBackgroundClones() func() error {
	cfg := config.NewDefault()
	// Clone management only needs Postgres, not Alertmanager.
	cfg.Alertmanager = nil
	ApplyIntegrationConnectionOverrides(cfg)
	admin, err := sharedAdminDB(cfg, logrus.StandardLogger())
	if err != nil {
		return func() error { return err }
	}

	p := &clonePool{admin: admin, drops: make(chan string, maxPendingDrops)}
	for range dropWorkers {
		p.workers.Add(1)
		go p.dropLoop()
	}
	for range spareClones {
		p.spares = append(p.spares, p.prepareClone())
	}

	poolMu.Lock()
	pool = p
	poolMu.Unlock()
	return p.close
}

// take returns a new clone and starts preparing a replacement for it.
func (p *clonePool) take() (string, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return "", errClonePoolClosed
	}
	clone := p.spares[0]
	p.spares = append(p.spares[1:], p.prepareClone())
	p.mu.Unlock()
	<-clone.done
	return clone.name, clone.err
}

// prepareClone starts creating a clone.
func (p *clonePool) prepareClone() *pendingClone {
	clone := &pendingClone{name: generateRandomDBName(""), done: make(chan struct{})}
	go func() {
		defer close(clone.done)
		ctx, cancel := context.WithTimeout(context.Background(), cloneTimeout)
		defer cancel()
		clone.err = createClone(ctx, p.admin, clone.name)
	}()
	return clone
}

func (p *clonePool) dropLoop() {
	defer p.workers.Done()
	for name := range p.drops {
		p.drop(name)
	}
}

func (p *clonePool) drop(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), cloneTimeout)
	defer cancel()
	if err := dropDatabase(ctx, p.admin, name); err != nil {
		p.mu.Lock()
		p.errs = append(p.errs, err)
		p.mu.Unlock()
	}
}

// enqueueDrop hands a database to a drop worker. It returns false once the pool is closing, in
// which case the caller drops synchronously.
func (p *clonePool) enqueueDrop(name string) bool {
	p.dropMu.RLock()
	defer p.dropMu.RUnlock()
	if p.dropsClosed {
		return false
	}
	p.drops <- name
	return true
}

func (p *clonePool) close() error {
	p.closeOnce.Do(func() { p.closeErr = p.closePool() })
	return p.closeErr
}

func (p *clonePool) closePool() error {
	poolMu.Lock()
	if pool == p {
		pool = nil
	}
	poolMu.Unlock()

	p.mu.Lock()
	p.closed = true
	unused := p.spares
	p.spares = nil
	p.mu.Unlock()

	// Return the unused clones through the same workers as the test databases.
	for _, clone := range unused {
		<-clone.done
		p.drops <- clone.name
	}

	p.dropMu.Lock()
	p.dropsClosed = true
	close(p.drops)
	p.dropMu.Unlock()
	p.workers.Wait()

	p.mu.Lock()
	defer p.mu.Unlock()
	return errors.Join(p.errs...)
}
