package testdb

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

const (
	// maxKeptConnections bounds the idle connections kept for one database.
	maxKeptConnections = 4
	// connectionResetTimeout bounds returning one connection to its initial state.
	connectionResetTimeout = 5 * time.Second
)

var errLeaseEnded = errors.New("the test database was returned with DeleteTestDB")

// keptConnections keeps application connections to one database open between specs. A new
// connection loads the catalogs and plans its first queries with empty caches, which costs the
// server more than the queries of most specs.
//
// Each spec gets its own sql.DB, so whatever a spec leaves running fails once DeleteTestDB has
// closed that sql.DB, the same as with a dropped database.
type keptConnections struct {
	mu   sync.Mutex
	idle []*stdlib.Conn
	// lease counts the specs that have used the database.
	lease int
}

// open returns a sql.DB for the next spec. dsn must be the same for every spec.
func (k *keptConnections) open(dsn string) (*sql.DB, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return sql.OpenDB(&leasedConnector{Connector: stdlib.GetConnector(*cfg), kept: k, lease: k.lease}), nil
}

// endLease stops connections the current spec still holds from being kept, and returns the
// server process IDs of those that are.
func (k *keptConnections) endLease() []int64 {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.lease++
	pids := make([]int64, 0, len(k.idle))
	for _, conn := range k.idle {
		pids = append(pids, int64(conn.Conn().PgConn().PID()))
	}
	return pids
}

func (k *keptConnections) close() {
	k.mu.Lock()
	idle := k.idle
	k.idle = nil
	k.lease++
	k.mu.Unlock()
	for _, conn := range idle {
		// The database is dropped with FORCE next, so a failed close changes nothing.
		_ = conn.Close()
	}
}

// leased reports whether the spec that got this lease still owns the database.
func (k *keptConnections) leased(lease int) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.lease == lease
}

func (k *keptConnections) take(lease int) (*stdlib.Conn, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.lease != lease {
		return nil, errLeaseEnded
	}
	n := len(k.idle)
	if n == 0 {
		return nil, nil
	}
	conn := k.idle[n-1]
	k.idle = k.idle[:n-1]
	return conn, nil
}

// put keeps conn if the spec that used it still owns the database.
func (k *keptConnections) put(conn *stdlib.Conn, lease int) bool {
	if resetConnection(conn.Conn()) != nil {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.lease != lease || len(k.idle) >= maxKeptConnections {
		return false
	}
	k.idle = append(k.idle, conn)
	return true
}

// resetConnection returns conn to the state of a new connection. Only the server's caches stay.
func resetConnection(conn *pgx.Conn) error {
	if conn.IsClosed() {
		return errors.New("connection is closed")
	}
	if status := conn.PgConn().TxStatus(); status != 'I' {
		return fmt.Errorf("connection has an open transaction: %c", status)
	}
	ctx, cancel := context.WithTimeout(context.Background(), connectionResetTimeout)
	defer cancel()
	// Also clears pgx's own record of the prepared statements that DISCARD ALL removes.
	if err := conn.DeallocateAll(ctx); err != nil {
		return err
	}
	_, err := conn.PgConn().Exec(ctx, "DISCARD ALL").ReadAll()
	return err
}

// leasedConnector uses a kept connection if there is one, and otherwise opens a new one.
type leasedConnector struct {
	driver.Connector
	kept  *keptConnections
	lease int
}

func (c *leasedConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.kept.take(c.lease)
	if err != nil {
		return nil, err
	}
	if conn == nil {
		opened, err := c.Connector.Connect(ctx)
		if err != nil {
			return nil, err
		}
		var ok bool
		if conn, ok = opened.(*stdlib.Conn); !ok {
			return nil, errors.Join(fmt.Errorf("unexpected connection type %T", opened), opened.Close())
		}
		// sql.DB hands this connection to the caller even if it was closed in the meantime, and
		// the database may already belong to another spec. If it does not yet, reset sees the
		// connection and has the database dropped.
		if !c.kept.leased(c.lease) {
			return nil, errors.Join(errLeaseEnded, conn.Close())
		}
	}
	return &leasedConn{Conn: conn, kept: c.kept, lease: c.lease}, nil
}

// leasedConn is a connection of one spec's sql.DB.
type leasedConn struct {
	*stdlib.Conn
	kept  *keptConnections
	lease int
}

// Close is called when the spec's sql.DB is closed or finds the connection broken.
func (c *leasedConn) Close() error {
	if c.kept.put(c.Conn, c.lease) {
		return nil
	}
	return c.Conn.Close()
}
