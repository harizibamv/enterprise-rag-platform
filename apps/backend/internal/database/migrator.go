package database

import (
	"context"
	"embed"
	"fmt"
	"io/fs"

	"github.com/jackc/pgx/v5"
	tern "github.com/jackc/tern/v2/migrate"

	"enterprise-rag-platform/backend/internal/config"
)

//go:embed migrations/*.sql
var migrations embed.FS

// OwnerConn opens a single connection as the schema owner, for migrations and index changes.
func OwnerConn(ctx context.Context, cfg config.Database) (*pgx.Conn, error) {
	return pgx.Connect(ctx, DSN(cfg, cfg.OwnerUser, cfg.OwnerPassword))
}

// Migrate applies the schema as the owner role and gives the application role its password.
// It is a separate command and never runs when a service starts.
func Migrate(ctx context.Context, cfg config.Database) (from, to int32, err error) {
	conn, err := OwnerConn(ctx, cfg)
	if err != nil {
		return 0, 0, fmt.Errorf("connect as owner: %w", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()

	m, err := tern.NewMigrator(ctx, conn, "public.schema_version")
	if err != nil {
		return 0, 0, fmt.Errorf("create migrator: %w", err)
	}
	sub, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return 0, 0, err
	}
	if err := m.LoadMigrations(sub); err != nil {
		return 0, 0, fmt.Errorf("load migrations: %w", err)
	}
	if from, err = m.GetCurrentVersion(ctx); err != nil {
		return 0, 0, fmt.Errorf("read schema version: %w", err)
	}
	if err := m.Migrate(ctx); err != nil {
		return from, 0, fmt.Errorf("apply migrations: %w", err)
	}
	if to, err = m.GetCurrentVersion(ctx); err != nil {
		return from, 0, err
	}
	// ALTER ROLE takes no parameters, so PostgreSQL's own quoting builds the statement.
	var stmt string
	if err := conn.QueryRow(ctx, "SELECT format('ALTER ROLE %I LOGIN PASSWORD %L', $1::text, $2::text)", cfg.User, cfg.Password).Scan(&stmt); err != nil {
		return from, to, err
	}
	if _, err := conn.Exec(ctx, stmt); err != nil {
		return from, to, fmt.Errorf("set application role password: %w", err)
	}
	return from, to, nil
}

// EnsureGeneration creates and activates the first index generation. It changes nothing when one is active.
func EnsureGeneration(ctx context.Context, conn *pgx.Conn, embedModel, version string, dims int, strategy string) error {
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", GenerationLock); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM index_generations WHERE status = 'active')").Scan(&exists); err != nil || exists {
			return err
		}
		var id int64
		if err := tx.QueryRow(ctx, "SELECT create_generation($1, $2, $3, $4)", embedModel, version, dims, strategy).Scan(&id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "UPDATE index_generations SET status = 'active', activated_at = now() WHERE id = $1", id)
		return err
	})
}

// GenerationLock is held shared while publishing and exclusively while switching generations.
const GenerationLock int64 = 7241002
