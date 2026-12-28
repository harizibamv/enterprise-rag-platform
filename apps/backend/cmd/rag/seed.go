package main

import (
	"context"
	"errors"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/corpus"
	"enterprise-rag-platform/backend/internal/database"
	"enterprise-rag-platform/backend/internal/service"
)

const demoTenant = "kettleway"

// seed creates the fictional company, its users and its documents. It can run again safely.
func seed(ctx context.Context, cfg *config.Config) error {
	if cfg.Env == "production" {
		return errors.New("seed must not run in production")
	}
	if cfg.Ingest.WatchRoot == "" {
		return errors.New("RAG_INGEST__WATCH_ROOT is required")
	}
	conn, err := database.OwnerConn(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		var tenant uuid.UUID
		if err := tx.QueryRow(ctx, `INSERT INTO tenants (id, external_id, name) VALUES ($1, $2, 'Kettleway')
			ON CONFLICT (external_id) DO UPDATE SET name = excluded.name RETURNING id`, service.NewID(), demoTenant).Scan(&tenant); err != nil {
			return err
		}
		user := func(name, role string, clearance int16, groups []string) error {
			var id uuid.UUID
			if err := tx.QueryRow(ctx, `INSERT INTO users (tenant_id, id, subject, role, clearance) VALUES ($1, $2, $3, $4, $5)
				ON CONFLICT (tenant_id, subject) DO UPDATE SET role = excluded.role, clearance = excluded.clearance RETURNING id`, tenant, service.NewID(), name, role, clearance).Scan(&id); err != nil {
				return err
			}
			for _, g := range groups {
				if _, err := tx.Exec(ctx, "INSERT INTO groups VALUES ($1, $2) ON CONFLICT DO NOTHING", tenant, g); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, "INSERT INTO group_members VALUES ($1, $2, $3) ON CONFLICT DO NOTHING", tenant, g, id); err != nil {
					return err
				}
			}
			return nil
		}
		for name, p := range corpus.Personas {
			if err := user(name, "member", p.Clearance, p.Groups); err != nil {
				return err
			}
		}
		return user("admin", "admin", 3, []string{"legal", "support"})
	})
	if err != nil {
		return err
	}
	docs, _ := corpus.Generate()
	return corpus.Write(filepath.Join(cfg.Ingest.WatchRoot, demoTenant), docs)
}
