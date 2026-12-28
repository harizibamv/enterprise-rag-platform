// Package database owns the PostgreSQL pool, tenant-scoped transactions and migrations.
package database

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"enterprise-rag-platform/backend/internal/config"
)

const (
	pingTimeout    = 10 * time.Second
	connectTimeout = 5 * time.Second
)

type Database struct {
	Pool *pgxpool.Pool
	// pairs limits callers that hold two connections at once, so that a full pool cannot deadlock.
	pairs chan struct{}
}

// DSN builds a connection string. url.UserPassword escapes both parts correctly.
func DSN(cfg config.Database, user, password string) string {
	u := url.URL{
		Scheme:   "postgres",
		User:     url.UserPassword(user, password),
		Host:     net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
		Path:     "/" + cfg.Name,
		RawQuery: url.Values{"sslmode": {cfg.SSLMode}}.Encode(),
	}
	return u.String()
}

// PoolConfig applies every configured pool limit.
func PoolConfig(cfg config.Database) (*pgxpool.Config, error) {
	pc, err := pgxpool.ParseConfig(DSN(cfg, cfg.User, cfg.Password))
	if err != nil {
		return nil, fmt.Errorf("parse pool config: %w", err)
	}
	pc.MaxConns = cfg.MaxConns
	pc.MinConns = cfg.MinConns
	pc.MaxConnLifetime = cfg.MaxConnLifetime
	pc.MaxConnIdleTime = cfg.MaxConnIdleTime
	pc.ConnConfig.ConnectTimeout = connectTimeout
	pc.ConnConfig.RuntimeParams["statement_timeout"] = strconv.FormatInt(cfg.StatementLimit.Milliseconds(), 10)
	pc.ConnConfig.RuntimeParams["idle_in_transaction_session_timeout"] = "60000"
	pc.ConnConfig.RuntimeParams["application_name"] = "enterprise-rag-platform"
	return pc, nil
}

func New(ctx context.Context, cfg config.Database) (*Database, error) {
	pc, err := PoolConfig(cfg)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("create pool: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, pingTimeout)
	defer cancel()
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return &Database{Pool: pool, pairs: make(chan struct{}, max(1, int(cfg.MaxConns)/2))}, nil
}

func (db *Database) Close() { db.Pool.Close() }

// ErrNoTenant is returned when a tenant transaction is requested without a tenant.
var ErrNoTenant = errors.New("tenant is required")

func setTenant(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) error {
	if tenant == uuid.Nil {
		return ErrNoTenant
	}
	if _, err := tx.Exec(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenant.String()); err != nil {
		return fmt.Errorf("set tenant: %w", err)
	}
	return nil
}

// InTenant runs fn in a transaction that row-level security limits to one tenant.
func (db *Database) InTenant(ctx context.Context, tenant uuid.UUID, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, db.Pool, func(tx pgx.Tx) error {
		if err := setTenant(ctx, tx, tenant); err != nil {
			return err
		}
		return fn(tx)
	})
}

// InSystem runs fn without a tenant. Row-level security then hides every tenant table, so
// only the tenant registry, the outbox and index generations are reachable.
func (db *Database) InSystem(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, db.Pool, fn)
}

// InSharedSnapshot runs two read-only functions in parallel that see exactly the same data.
func (db *Database) InSharedSnapshot(ctx context.Context, tenant uuid.UUID, first, second func(context.Context, pgx.Tx) error) (err1, err2 error) {
	select {
	case db.pairs <- struct{}{}:
		defer func() { <-db.pairs }()
	case <-ctx.Done():
		return ctx.Err(), ctx.Err()
	}
	opts := pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}
	tx1, err := db.Pool.BeginTx(ctx, opts)
	if err != nil {
		return err, err
	}
	defer func() { _ = tx1.Rollback(context.WithoutCancel(ctx)) }()
	var snapshot string
	if err := tx1.QueryRow(ctx, "SELECT pg_export_snapshot(), set_config('app.tenant_id', $1, true)", tenant.String()).Scan(&snapshot, nil); err != nil {
		return err, err
	}
	tx2, err := db.Pool.BeginTx(ctx, opts)
	if err != nil {
		return err, err
	}
	defer func() { _ = tx2.Rollback(context.WithoutCancel(ctx)) }()
	// The snapshot name comes from PostgreSQL and SET does not take parameters.
	if _, err := tx2.Exec(ctx, "SET TRANSACTION SNAPSHOT '"+snapshot+"'"); err != nil {
		return err, err
	}
	if err := setTenant(ctx, tx2, tenant); err != nil {
		return err, err
	}
	done := make(chan error, 1)
	go func() { done <- second(ctx, tx2) }()
	err1 = first(ctx, tx1)
	err2 = <-done
	return err1, err2
}
