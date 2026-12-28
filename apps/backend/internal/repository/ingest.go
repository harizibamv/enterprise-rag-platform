package repository

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"

	"enterprise-rag-platform/backend/internal/database"
	"enterprise-rag-platform/backend/internal/lib/chunk"
	"enterprise-rag-platform/backend/internal/lib/embed"
	"enterprise-rag-platform/backend/internal/lib/guard"
	"enterprise-rag-platform/backend/internal/model"
)

type Generation struct {
	ID       int64
	Info     embed.Info
	Strategy string
	Active   bool
}

// LiveGenerations returns the active generation first, then those being built.
func LiveGenerations(ctx context.Context, tx pgx.Tx) ([]Generation, error) {
	rows, err := tx.Query(ctx, "SELECT id, model, model_version, dims, strategy, status = 'active' FROM index_generations WHERE status IN ('active', 'building') ORDER BY status, id")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (g Generation, err error) {
		err = row.Scan(&g.ID, &g.Info.Model, &g.Info.Version, &g.Info.Dims, &g.Strategy, &g.Active)
		return g, err
	})
}

// Version is what a pipeline stage needs to know.
type Version struct {
	Attempts int
	BlobKey  string
	Filename string
}

// BeginStage claims a version for a stage. It returns pgx.ErrNoRows when the stage was already
// done, or the document was deleted, so a repeated task does nothing.
func BeginStage(ctx context.Context, tx pgx.Tx, t model.Task, stage string) (v Version, err error) {
	err = tx.QueryRow(ctx, `UPDATE document_versions SET state = $4, updated_at = now()
		WHERE tenant_id = $1 AND document_id = $2 AND version = $3
		  AND (state = $4 OR (state = 'RETRYING' AND resume_state = $4) OR (state = 'DISCOVERED' AND $4 = 'INGESTING'))
		RETURNING attempts, blob_key, filename`, t.TenantID, t.DocumentID, t.Version, stage).Scan(&v.Attempts, &v.BlobKey, &v.Filename)
	return v, err
}

// FinishStage moves to the next state. It reports false when another worker was faster.
func FinishStage(ctx context.Context, tx pgx.Tx, t model.Task, stage, next string) (bool, error) {
	tag, err := tx.Exec(ctx, `UPDATE document_versions SET state = $5, attempts = 0, resume_state = NULL, error_code = NULL, error = NULL, updated_at = now(),
			indexed_at = CASE WHEN $5 = 'INDEXED' THEN now() ELSE indexed_at END
		WHERE tenant_id = $1 AND document_id = $2 AND version = $3 AND state = $4`, t.TenantID, t.DocumentID, t.Version, stage, next)
	return tag.RowsAffected() == 1, err
}

// FailStage records one failed attempt. The attempts check stops a duplicate from counting twice.
func FailStage(ctx context.Context, tx pgx.Tx, t model.Task, stage, next string, attempts int, code, detail string) (bool, error) {
	tag, err := tx.Exec(ctx, `UPDATE document_versions SET state = $5, resume_state = $4, attempts = attempts + 1, error_code = $7, error = $8, updated_at = now()
		WHERE tenant_id = $1 AND document_id = $2 AND version = $3 AND state = $4 AND attempts = $6`, t.TenantID, t.DocumentID, t.Version, stage, next, attempts, code, detail)
	return tag.RowsAffected() == 1, err
}

func SetMIME(ctx context.Context, tx pgx.Tx, t model.Task, mime string) error {
	_, err := tx.Exec(ctx, "UPDATE document_versions SET mime = $4 WHERE tenant_id = $1 AND document_id = $2 AND version = $3", t.TenantID, t.DocumentID, t.Version, mime)
	return err
}

// SetSourceTitle replaces the file name of a connector document with its first heading. People
// choose the title of an upload themselves.
func SetSourceTitle(ctx context.Context, tx pgx.Tx, t model.Task, title string) error {
	_, err := tx.Exec(ctx, "UPDATE documents SET title = left($3, 300) WHERE tenant_id = $1 AND id = $2 AND created_by IS NULL", t.TenantID, t.DocumentID, title)
	return err
}

// SaveChunks writes deterministic IDs, so repeating it changes nothing.
func SaveChunks(ctx context.Context, tx pgx.Tx, t model.Task, strategy string, chunks []chunk.Chunk) (flagged int, err error) {
	batch := &pgx.Batch{}
	for i, c := range chunks {
		suspicion := guard.Scan(c.Heading + "\n" + c.Text)
		if suspicion > guard.Clean {
			flagged++
		}
		batch.Queue(`INSERT INTO chunks (tenant_id, id, document_id, version, strategy, idx, text, heading, page_from, page_to, start_offset, end_offset, tokens, suspicion)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14) ON CONFLICT (tenant_id, id) DO NOTHING`,
			t.TenantID, chunk.ID(t.DocumentID.String(), t.Version, i, strategy), t.DocumentID, t.Version, strategy, i, c.Text, c.Heading, c.Page, c.PageEnd, c.Start, c.End, c.Tokens, suspicion)
	}
	return flagged, tx.SendBatch(ctx, batch).Close()
}

type ChunkText struct {
	ID   string
	Text string
}

// ChunksWithoutEmbedding returns the next chunks that a generation still needs.
func ChunksWithoutEmbedding(ctx context.Context, tx pgx.Tx, t model.Task, g Generation, limit int) ([]ChunkText, error) {
	rows, err := tx.Query(ctx, `SELECT c.id, c.heading || E'\n' || c.text FROM chunks c
		WHERE c.tenant_id = $1 AND c.document_id = $2 AND c.version = $3 AND c.strategy = $4
		  AND NOT EXISTS (SELECT 1 FROM chunk_embeddings e WHERE e.tenant_id = c.tenant_id AND e.generation_id = $5 AND e.chunk_id = c.id)
		ORDER BY c.idx LIMIT $6`, t.TenantID, t.DocumentID, t.Version, g.Strategy, g.ID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[ChunkText])
}

func SaveEmbeddings(ctx context.Context, tx pgx.Tx, t model.Task, g Generation, chunks []ChunkText, vectors [][]float32) error {
	batch := &pgx.Batch{}
	for i, c := range chunks {
		// The chunk can disappear when its document is deleted meanwhile, so select it again.
		batch.Queue(`INSERT INTO chunk_embeddings (tenant_id, generation_id, chunk_id, document_id, version, embedding)
			SELECT tenant_id, $2, id, document_id, version, $4::halfvec FROM chunks WHERE tenant_id = $1 AND id = $3 ON CONFLICT DO NOTHING`,
			t.TenantID, g.ID, c.ID, pgvector.NewHalfVector(vectors[i]))
	}
	batch.Queue("UPDATE document_versions SET updated_at = now() WHERE tenant_id = $1 AND document_id = $2 AND version = $3", t.TenantID, t.DocumentID, t.Version)
	return tx.SendBatch(ctx, batch).Close()
}

// LockDocument returns the live version. It returns pgx.ErrNoRows for a deleted document.
func LockDocument(ctx context.Context, tx pgx.Tx, tenant, document uuid.UUID) (active int, err error) {
	err = tx.QueryRow(ctx, "SELECT coalesce(active_version, 0) FROM documents WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NULL FOR UPDATE", tenant, document).Scan(&active)
	return active, err
}

func LockGenerationsShared(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock_shared($1)", database.GenerationLock)
	return err
}

// ReplaceEntries swaps a document's rows in one generation. The caller holds the document lock.
// It reports false, and changes nothing, when embeddings are missing. Hostile chunks stay out.
func ReplaceEntries(ctx context.Context, tx pgx.Tx, t model.Task, g Generation) (complete bool, err error) {
	err = tx.QueryRow(ctx, `SELECT count(*) > 0 AND count(*) = count(e.chunk_id) FROM chunks c
		LEFT JOIN chunk_embeddings e ON e.tenant_id = c.tenant_id AND e.generation_id = $5 AND e.chunk_id = c.id
		WHERE c.tenant_id = $1 AND c.document_id = $2 AND c.version = $3 AND c.strategy = $4`, t.TenantID, t.DocumentID, t.Version, g.Strategy, g.ID).Scan(&complete)
	if err != nil || !complete {
		return false, err
	}
	if _, err = tx.Exec(ctx, "DELETE FROM search_entries WHERE generation_id = $1 AND tenant_id = $2 AND document_id = $3", g.ID, t.TenantID, t.DocumentID); err != nil {
		return false, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO search_entries (generation_id, tenant_id, chunk_id, document_id, version, acl_set_id, classification, suspicion, embedding, tsv)
		SELECT e.generation_id, c.tenant_id, c.id, c.document_id, c.version, d.acl_set_id, d.classification, c.suspicion, e.embedding,
		       setweight(to_tsvector('english', c.heading), 'A') || setweight(to_tsvector('english', c.text), 'B')
		FROM chunks c JOIN chunk_embeddings e ON e.tenant_id = c.tenant_id AND e.generation_id = $5 AND e.chunk_id = c.id
		JOIN documents d ON d.tenant_id = c.tenant_id AND d.id = c.document_id
		WHERE c.tenant_id = $1 AND c.document_id = $2 AND c.version = $3 AND c.strategy = $4 AND c.suspicion < $6`,
		t.TenantID, t.DocumentID, t.Version, g.Strategy, g.ID, guard.Hostile); err != nil {
		return false, err
	}
	_, err = tx.Exec(ctx, "DELETE FROM chunk_embeddings WHERE tenant_id = $1 AND document_id = $2 AND version <= $3 AND generation_id = $4", t.TenantID, t.DocumentID, t.Version, g.ID)
	return true, err
}

// RemoveEntries takes an outdated document out of a generation that is still being built.
func RemoveEntries(ctx context.Context, tx pgx.Tx, t model.Task, g Generation) error {
	_, err := tx.Exec(ctx, "DELETE FROM search_entries WHERE generation_id = $1 AND tenant_id = $2 AND document_id = $3", g.ID, t.TenantID, t.DocumentID)
	return err
}

// Activate makes a version the live one and returns the time since it was discovered.
func Activate(ctx context.Context, tx pgx.Tx, t model.Task) (lag time.Duration, err error) {
	if _, err = tx.Exec(ctx, "UPDATE documents SET active_version = $3, updated_at = now() WHERE tenant_id = $1 AND id = $2", t.TenantID, t.DocumentID, t.Version); err != nil {
		return 0, err
	}
	if _, err = tx.Exec(ctx, "UPDATE document_versions SET state = 'SUPERSEDED', updated_at = now() WHERE tenant_id = $1 AND document_id = $2 AND version < $3 AND state = 'INDEXED'", t.TenantID, t.DocumentID, t.Version); err != nil {
		return 0, err
	}
	err = tx.QueryRow(ctx, "SELECT now() - created_at FROM document_versions WHERE tenant_id = $1 AND document_id = $2 AND version = $3", t.TenantID, t.DocumentID, t.Version).Scan(&lag)
	return lag, err
}

// PropagateACL copies a document's current permissions to its index rows. It reads them again, so
// the order of repeated tasks does not matter.
func PropagateACL(ctx context.Context, tx pgx.Tx, tenant, document uuid.UUID) (lag time.Duration, err error) {
	var set int64
	var class int16
	err = tx.QueryRow(ctx, `SELECT acl_set_id, classification, coalesce(now() - acl_changed_at, interval '0') FROM documents
		WHERE tenant_id = $1 AND id = $2 AND deleted_at IS NULL FOR UPDATE`, tenant, document).Scan(&set, &class, &lag)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if _, err = tx.Exec(ctx, `UPDATE search_entries SET acl_set_id = $3, classification = $4
		WHERE tenant_id = $1 AND document_id = $2 AND (acl_set_id, classification) IS DISTINCT FROM ($3, $4)`, tenant, document, set, class); err != nil {
		return 0, err
	}
	_, err = tx.Exec(ctx, "UPDATE documents SET acl_changed_at = NULL WHERE tenant_id = $1 AND id = $2", tenant, document)
	return lag, err
}

func DeletedBlobs(ctx context.Context, tx pgx.Tx, tenant, document uuid.UUID) ([]string, error) {
	rows, err := tx.Query(ctx, "SELECT blob_key FROM document_versions WHERE tenant_id = $1 AND document_id = $2 AND state = 'DELETED'", tenant, document)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

type Tenant struct {
	ID       uuid.UUID
	External string
}

func Tenants(ctx context.Context, tx pgx.Tx) ([]Tenant, error) {
	rows, err := tx.Query(ctx, "SELECT id, external_id FROM tenants ORDER BY id")
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Tenant])
}

type Stalled struct {
	Task  model.Task
	State string
}

// ClaimStalled finds unfinished versions that nothing has touched for a while and restarts their clock.
func ClaimStalled(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, idle time.Duration, limit int) ([]Stalled, error) {
	rows, err := tx.Query(ctx, `UPDATE document_versions v SET updated_at = now() FROM (
			SELECT document_id, version FROM document_versions
			WHERE tenant_id = $1 AND state IN ('DISCOVERED','INGESTING','PROCESSING','CHUNKING','EMBEDDING','RETRYING') AND updated_at < now() - $2::interval
			ORDER BY updated_at LIMIT $3 FOR UPDATE SKIP LOCKED) s
		WHERE v.tenant_id = $1 AND v.document_id = s.document_id AND v.version = s.version
		RETURNING v.document_id, v.version, CASE WHEN v.state = 'RETRYING' THEN v.resume_state ELSE v.state END, v.trace_parent`, tenant, idle, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (s Stalled, err error) {
		s.Task.TenantID = tenant
		err = row.Scan(&s.Task.DocumentID, &s.Task.Version, &s.State, &s.Task.TraceParent)
		return s, err
	})
}

func CountFailed(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) (n int, err error) {
	err = tx.QueryRow(ctx, "SELECT count(*) FROM document_versions WHERE tenant_id = $1 AND state = 'FAILED'", tenant).Scan(&n)
	return n, err
}

// FailedDocuments lists readable documents whose newest version is a dead letter.
func FailedDocuments(ctx context.Context, tx pgx.Tx, u model.User, sets []int64, before uuid.UUID, limit int) ([]model.Document, error) {
	rows, err := tx.Query(ctx, "SELECT "+documentColumns+documentFrom+" AND v.state = 'FAILED' AND d.id < $4 ORDER BY d.id DESC LIMIT $5", u.TenantID, sets, u.Clearance, before, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanDocument)
}

// Requeue takes the newest version out of FAILED and returns the stage to resume.
func Requeue(ctx context.Context, tx pgx.Tx, tenant, document uuid.UUID) (version int, stage string, err error) {
	err = tx.QueryRow(ctx, `UPDATE document_versions v SET state = 'RETRYING', attempts = 0, updated_at = now() FROM documents d
		WHERE d.tenant_id = $1 AND d.id = $2 AND v.tenant_id = d.tenant_id AND v.document_id = d.id AND v.version = d.latest_version AND v.state = 'FAILED'
		RETURNING v.version, v.resume_state`, tenant, document).Scan(&version, &stage)
	return version, stage, err
}

// SourceItem is what the index knows about one item of a connector.
type SourceItem struct {
	Document       uuid.UUID
	Item           string
	Principals     []string
	Classification int16
	Hash           []byte
	Deleted        bool
}

func SourceItems(ctx context.Context, tx pgx.Tx, tenant, source uuid.UUID) (map[string]SourceItem, error) {
	rows, err := tx.Query(ctx, `SELECT d.id, d.source_item_id, a.principals, d.classification, v.content_hash, d.deleted_at IS NOT NULL
		FROM documents d JOIN acl_sets a ON a.id = d.acl_set_id
		JOIN document_versions v ON v.tenant_id = d.tenant_id AND v.document_id = d.id AND v.version = d.latest_version
		WHERE d.tenant_id = $1 AND d.source_id = $2`, tenant, source)
	if err != nil {
		return nil, err
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[SourceItem])
	out := make(map[string]SourceItem, len(items))
	for _, i := range items {
		out[i.Item] = i
	}
	return out, err
}

// Restore brings back a deleted item that its source lists again.
func Restore(ctx context.Context, tx pgx.Tx, tenant, document uuid.UUID, set int64, classification int16) error {
	_, err := tx.Exec(ctx, "UPDATE documents SET deleted_at = NULL, acl_set_id = $3, classification = $4, acl_changed_at = NULL, updated_at = now() WHERE tenant_id = $1 AND id = $2", tenant, document, set, classification)
	return err
}

func RecordSync(ctx context.Context, tx pgx.Tx, tenant, source uuid.UUID, items int, failure string) error {
	_, err := tx.Exec(ctx, `UPDATE sources SET last_sync_at = now(), last_error = nullif($4, ''),
			item_count = CASE WHEN $4 = '' THEN $3 ELSE item_count END, last_success_at = CASE WHEN $4 = '' THEN now() ELSE last_success_at END
		WHERE tenant_id = $1 AND id = $2`, tenant, source, items, failure)
	return err
}
