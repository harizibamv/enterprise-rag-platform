package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"enterprise-rag-platform/backend/internal/database"
	"enterprise-rag-platform/backend/internal/lib/guard"
	"enterprise-rag-platform/backend/internal/model"
)

// AllowLongStatements raises the statement limit for one maintenance transaction.
func AllowLongStatements(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, "SET LOCAL statement_timeout = '5min'")
	return err
}

// DeleteStaleEntries removes index rows that do not belong to a live version. Rows are never
// edited from one version to another, so a row that is stale in this snapshot stays stale.
func DeleteStaleEntries(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) (int64, error) {
	tag, err := tx.Exec(ctx, `DELETE FROM search_entries e WHERE e.tenant_id = $1 AND NOT EXISTS (
		SELECT 1 FROM documents d JOIN chunks c ON c.tenant_id = d.tenant_id AND c.id = e.chunk_id AND c.suspicion < $2
		WHERE d.tenant_id = e.tenant_id AND d.id = e.document_id AND d.deleted_at IS NULL AND d.active_version = e.version)`, tenant, guard.Hostile)
	return tag.RowsAffected(), err
}

// incomplete finds live documents that a generation does not fully contain.
// $1 generation, $2 strategy, $3 hostile level.
const incomplete = ` FROM documents d WHERE d.deleted_at IS NULL AND d.active_version IS NOT NULL AND (
	NOT EXISTS (SELECT 1 FROM chunks c WHERE c.tenant_id = d.tenant_id AND c.document_id = d.id AND c.version = d.active_version AND c.strategy = $2)
	OR EXISTS (SELECT 1 FROM chunks c WHERE c.tenant_id = d.tenant_id AND c.document_id = d.id AND c.version = d.active_version AND c.strategy = $2 AND c.suspicion < $3
		AND NOT EXISTS (SELECT 1 FROM search_entries e WHERE e.generation_id = $1 AND e.tenant_id = c.tenant_id AND e.chunk_id = c.id)))`

func IncompleteDocuments(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, g Generation, limit int) ([]model.Task, error) {
	rows, err := tx.Query(ctx, "SELECT d.id, d.active_version"+incomplete+" AND d.tenant_id = $4 ORDER BY d.id LIMIT $5", g.ID, g.Strategy, guard.Hostile, tenant, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (model.Task, error) {
		t := model.Task{TenantID: tenant}
		return t, row.Scan(&t.DocumentID, &t.Version)
	})
}

// IsIncomplete is the same question for one document.
func IsIncomplete(ctx context.Context, tx pgx.Tx, t model.Task, g Generation) (yes bool, err error) {
	err = tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1"+incomplete+" AND d.tenant_id = $4 AND d.id = $5 AND d.active_version = $6)",
		g.ID, g.Strategy, guard.Hostile, t.TenantID, t.DocumentID, t.Version).Scan(&yes)
	return yes, err
}

// WrongPermissions lists documents whose index rows disagree with them. Changes of the last
// minutes are left out, because their propagation is still on its way.
func WrongPermissions(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, limit int) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, `SELECT DISTINCT d.id FROM search_entries e JOIN documents d ON d.tenant_id = e.tenant_id AND d.id = e.document_id
		WHERE e.tenant_id = $1 AND (e.acl_set_id, e.classification) IS DISTINCT FROM (d.acl_set_id, d.classification)
		  AND (d.acl_changed_at IS NULL OR d.acl_changed_at < now() - interval '5 minutes') LIMIT $2`, tenant, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
}

// BlobKeys maps every key that a version refers to, to whether that version is deleted.
func BlobKeys(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) (map[string]bool, error) {
	rows, err := tx.Query(ctx, "SELECT blob_key, state = 'DELETED' FROM document_versions WHERE tenant_id = $1", tenant)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	var key string
	var deleted bool
	_, err = pgx.ForEachRow(rows, []any{&key, &deleted}, func() error { out[key] = deleted; return nil })
	return out, err
}

func ScrubMessages(ctx context.Context, tx pgx.Tx, document uuid.UUID) error {
	_, err := tx.Exec(ctx, "SELECT scrub_messages($1)", document)
	return err
}

// retention lists what expires, in an order that respects references. Each statement removes at
// most $2 rows, so locks stay short.
var retention = []string{
	`DELETE FROM chunks WHERE (tenant_id, id) IN (SELECT c.tenant_id, c.id FROM document_versions v
		JOIN chunks c ON c.tenant_id = v.tenant_id AND c.document_id = v.document_id AND c.version = v.version
		WHERE v.tenant_id = $1 AND v.state = 'SUPERSEDED' AND v.updated_at < now() - interval '24 hours' LIMIT $2)`,
	`DELETE FROM documents WHERE (tenant_id, id) IN (SELECT d.tenant_id, d.id FROM documents d
		WHERE d.tenant_id = $1 AND d.deleted_at < now() - interval '90 days'
		  AND NOT EXISTS (SELECT 1 FROM document_versions v WHERE v.tenant_id = d.tenant_id AND v.document_id = d.id) LIMIT $2)`,
	`DELETE FROM conversations WHERE (tenant_id, id) IN (SELECT tenant_id, id FROM conversations
		WHERE tenant_id = $1 AND updated_at < now() - interval '90 days' LIMIT $2)`,
	`DELETE FROM idempotency_keys WHERE (tenant_id, user_id, key) IN (SELECT tenant_id, user_id, key FROM idempotency_keys
		WHERE tenant_id = $1 AND created_at < now() - interval '24 hours' LIMIT $2)`,
}

// ExpireVersions removes old versions and returns their blobs. The version that a document points
// to, and the newest one, always stay.
func ExpireVersions(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, limit int) ([]string, error) {
	rows, err := tx.Query(ctx, `DELETE FROM document_versions WHERE (tenant_id, document_id, version) IN (
			SELECT v.tenant_id, v.document_id, v.version FROM document_versions v JOIN documents d ON d.tenant_id = v.tenant_id AND d.id = v.document_id
			WHERE v.tenant_id = $1 AND (
				v.state = 'SUPERSEDED' AND v.updated_at < now() - interval '30 days' AND v.version <> d.latest_version AND v.version IS DISTINCT FROM d.active_version
				OR v.state = 'DELETED' AND d.deleted_at < now() - interval '90 days') LIMIT $2)
		RETURNING blob_key`, tenant, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// ExpireRows runs one retention step and reports how many rows it removed. ok is false after the last step.
func ExpireRows(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, step, limit int) (removed int64, ok bool, err error) {
	if step >= len(retention) {
		return 0, false, nil
	}
	tag, err := tx.Exec(ctx, retention[step], tenant, limit)
	return tag.RowsAffected(), true, err
}

func ExpireOutbox(ctx context.Context, tx pgx.Tx, limit int) (int64, error) {
	tag, err := tx.Exec(ctx, "DELETE FROM outbox WHERE id IN (SELECT id FROM outbox WHERE dispatched_at < now() - interval '24 hours' LIMIT $1)", limit)
	return tag.RowsAffected(), err
}

var ErrIncomplete = errors.New("the generation does not contain every document yet")

// SwitchGeneration makes a complete generation the active one, in one step. The old one keeps
// receiving updates, so switching back works the same way. It needs the owner's connection.
func SwitchGeneration(ctx context.Context, conn *pgx.Conn, id int64) error {
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		// Publishing waits meanwhile, so nothing can become incomplete between the count and the switch.
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", database.GenerationLock); err != nil {
			return err
		}
		g, err := GenerationByID(ctx, tx, id)
		if err != nil {
			return fmt.Errorf("find generation %d: %w", id, err)
		}
		if g.Active {
			return nil
		}
		var missing int
		if err := tx.QueryRow(ctx, "SELECT count(*)"+incomplete, g.ID, g.Strategy, guard.Hostile).Scan(&missing); err != nil {
			return err
		}
		if missing > 0 {
			return fmt.Errorf("%w: %d missing", ErrIncomplete, missing)
		}
		if _, err := tx.Exec(ctx, "UPDATE index_generations SET status = 'building' WHERE status = 'active'"); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE index_generations SET status = 'active', activated_at = now() WHERE id = $1", id)
		return err
	})
}

// RetireGeneration deletes a generation that is not active.
func RetireGeneration(ctx context.Context, conn *pgx.Conn, id int64) error {
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '10s'"); err != nil { // Do not queue behind long reads.
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", database.GenerationLock); err != nil {
			return err
		}
		g, err := GenerationByID(ctx, tx, id)
		if err != nil {
			return fmt.Errorf("find generation %d: %w", id, err)
		}
		if g.Active {
			return errors.New("the active generation cannot be retired")
		}
		for _, q := range []string{
			"UPDATE index_generations SET status = 'retired', retired_at = now() WHERE id = $1",
			"DELETE FROM chunk_embeddings WHERE generation_id = $1",
			"DELETE FROM chunks WHERE $1 > 0 AND strategy NOT IN (SELECT strategy FROM index_generations WHERE status <> 'retired')",
		} {
			if _, err := tx.Exec(ctx, q, id); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, fmt.Sprintf("DROP TABLE %s", pgx.Identifier{fmt.Sprintf("search_entries_g%d", id)}.Sanitize()))
		return err
	})
}
