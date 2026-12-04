package db

import (
	"context"
	"database/sql"
	"sync"
)

// conn is the *sql.DB with a cache of prepared statements for
// ExecContext / QueryContext / QueryRowContext. The SQLite driver parses a
// statement on every call; for the session upsert that parsing was most of
// what a hook cost. Statements are keyed by their text, so the queries
// built at run time (IN lists) can't grow it past stmtCacheMax — those just
// run unprepared.
type conn struct {
	*sql.DB
	mu    sync.Mutex
	stmts map[string]*sql.Stmt
}

const stmtCacheMax = 256

func newConn(db *sql.DB) *conn { return &conn{DB: db, stmts: map[string]*sql.Stmt{}} }

func (c *conn) stmt(ctx context.Context, q string) *sql.Stmt {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.stmts[q]; ok {
		return s
	}
	if len(c.stmts) >= stmtCacheMax {
		return nil
	}
	s, err := c.DB.PrepareContext(context.WithoutCancel(ctx), q)
	if err != nil {
		return nil // let the plain call report it
	}
	c.stmts[q] = s
	return s
}

func (c *conn) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	if s := c.stmt(ctx, q); s != nil {
		return s.ExecContext(ctx, args...)
	}
	return c.DB.ExecContext(ctx, q, args...)
}

func (c *conn) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	if s := c.stmt(ctx, q); s != nil {
		return s.QueryContext(ctx, args...)
	}
	return c.DB.QueryContext(ctx, q, args...)
}

func (c *conn) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	if s := c.stmt(ctx, q); s != nil {
		return s.QueryRowContext(ctx, args...)
	}
	return c.DB.QueryRowContext(ctx, q, args...)
}

func (c *conn) Close() error {
	c.mu.Lock()
	for q, s := range c.stmts {
		_ = s.Close()
		delete(c.stmts, q)
	}
	c.mu.Unlock()
	return c.DB.Close()
}
