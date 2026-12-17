package db

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

func Connect(ctx context.Context, url string) (*pgxpool.Pool, error) {
	return pgxpool.New(ctx, url)
}

// WaitForDB retries a ping until Postgres answers or the timeout passes.
func WaitForDB(ctx context.Context, pool *pgxpool.Pool, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		err := pool.Ping(ctx)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("database not ready after %s: %w", timeout, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// ApplySchemaIfMissing runs schemaSQL only when the supplier table does not exist,
// so a second start never fails on existing tables.
func ApplySchemaIfMissing(ctx context.Context, pool *pgxpool.Pool, schemaSQL string) (applied bool, err error) {
	var exists bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.supplier') IS NOT NULL`).Scan(&exists); err != nil {
		return false, err
	}
	if exists {
		return false, nil
	}
	// No arguments: pgx uses the simple protocol, which allows many statements.
	if _, err := pool.Exec(ctx, schemaSQL); err != nil {
		return false, err
	}
	return true, nil
}

// Querier is satisfied by both *pgxpool.Pool and pgx.Tx, so the same code runs
// inside a transaction or on its own.
type Querier interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}
