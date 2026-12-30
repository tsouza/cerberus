package chclient

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// newHeldClient is New for a caller that ties one statement's answer to the
// server an earlier statement named: its queries run on one connection
// (heldConn) instead of the pool, so consecutive statements reach one server
// until one of them fails. The statement after a failure dials anew and can
// reach another. The client serves one goroutine at a time.
func newHeldClient(cfg Config) (*Client, error) {
	conn, err := openHeldConn(buildOptions(cfg))
	if err != nil {
		return nil, err
	}
	return assembleClientFromConn(cfg, conn, connTelemetry()), nil
}

// heldConn runs every Query on one connection, held from one statement to the
// next, and dials another only after a statement failed.
//
// The driver's pool gives no such guarantee: a statement's rows end before the
// driver returns their connection to the pool, so the next statement can find
// the pool empty and dial a second connection, and a pooled connection past
// its lifetime is replaced between two statements. Behind a load balancer that
// connection can reach another server.
//
// Every other method is the embedded pool's, so the kill of a statement whose
// connection broke (killDataShardQuery) runs apart from the held connection.
type heldConn struct {
	driver.Conn
	db   *sql.DB
	held *sql.Conn
}

// openHeldConn returns a heldConn that dials with opts. It dials nothing until
// the first statement.
func openHeldConn(opts *clickhouse.Options) (*heldConn, error) {
	pool, err := clickhouse.Open(opts)
	if err != nil {
		return nil, fmt.Errorf("chclient: open: %w", err)
	}
	// Left at the driver's default, far longer than a held connection lives:
	// a lifetime that ends while the connection is held would replace it.
	held := *opts
	held.ConnMaxLifetime = 0
	db := clickhouse.OpenDB(&held)
	// A released connection is closed, never handed to a later statement.
	db.SetMaxIdleConns(-1)
	return &heldConn{Conn: pool, db: db}, nil
}

// Query runs the statement on the held connection, dialling it first when none
// is held. A statement that fails, here or while its rows are read, closes the
// connection.
func (h *heldConn) Query(ctx context.Context, query string, args ...any) (driver.Rows, error) {
	if h.held == nil {
		held, err := h.db.Conn(ctx)
		if err != nil {
			return nil, err
		}
		h.held = held
	}
	rows, err := h.held.QueryContext(ctx, query, args...)
	if err != nil {
		h.drop()
		return nil, err
	}
	return &heldRows{rows: rows, conn: h}, nil
}

// drop closes the held connection, if any.
func (h *heldConn) drop() {
	if h.held == nil {
		return
	}
	_ = h.held.Close()
	h.held = nil
}

// Stats counts the held connection alone.
func (h *heldConn) Stats() driver.Stats {
	s := h.db.Stats()
	return driver.Stats{MaxOpenConns: s.MaxOpenConnections, Open: s.InUse, Idle: s.Idle}
}

// Close closes the held connection, the handle that dialled it, and the
// embedded pool.
func (h *heldConn) Close() error {
	h.drop()
	return errors.Join(h.db.Close(), h.Conn.Close())
}

// heldRows are the rows of one statement on a heldConn. The embedded
// driver.Rows is nil: database/sql rows have no equivalent of the methods not
// defined here, and no caller of a held client uses them.
type heldRows struct {
	driver.Rows
	rows *sql.Rows
	conn *heldConn
}

func (r *heldRows) Next() bool             { return r.rows.Next() }
func (r *heldRows) Scan(dest ...any) error { return r.rows.Scan(dest...) }
func (r *heldRows) Err() error             { return r.rows.Err() }

// Columns returns nil once the rows are closed.
func (r *heldRows) Columns() []string {
	columns, _ := r.rows.Columns()
	return columns
}

// Close ends the statement, and closes the held connection when the statement
// failed while its rows were read.
func (r *heldRows) Close() error {
	err := r.rows.Close()
	if err != nil || r.rows.Err() != nil {
		r.conn.drop()
	}
	return err
}
