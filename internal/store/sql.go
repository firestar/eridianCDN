package store

import (
	"context"
	"database/sql"
)

// Feature packages that own tables (added as migrations in migrate.go, e.g.
// internal/auth's auth_* tables) read and write them through these methods so
// their statements join the same transaction as resource writes and audit
// events. Errors come back typed (never raw driver text on the wire).

// Context is the context the transaction runs under.
func (r *ReadTx) Context() context.Context { return r.ctx }

// QueryRow runs a single-row query in the transaction. Scan errors other
// than sql.ErrNoRows should be passed through DBError.
func (r *ReadTx) QueryRow(query string, args ...any) *sql.Row {
	return r.q.QueryRowContext(r.ctx, query, args...)
}

// Query runs a query in the transaction.
func (r *ReadTx) Query(query string, args ...any) (*sql.Rows, error) {
	rows, err := r.q.QueryContext(r.ctx, query, args...)
	return rows, dbErr(r.ctx, err, "query")
}

// Exec runs a statement in the write transaction and returns the number of
// rows it changed.
func (tx *Tx) Exec(query string, args ...any) (int64, error) {
	res, err := tx.q.ExecContext(tx.ctx, query, args...)
	if err != nil {
		return 0, dbErr(tx.ctx, err, "exec")
	}
	n, err := res.RowsAffected()
	return n, dbErr(tx.ctx, err, "exec")
}

// DBError converts a driver error from QueryRow/Scan into a typed API error;
// op names the operation for logs. nil stays nil.
func DBError(ctx context.Context, err error, op string) error { return dbErr(ctx, err, op) }

// Nanos and FromNanos convert between time.Time and the integer UTC
// nanosecond timestamps used in every table (0 means unset).
var (
	Nanos     = nanos
	FromNanos = fromNanos
)
