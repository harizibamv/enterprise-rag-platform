package repository

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"enterprise-rag-platform/backend/internal/model"
)

// OwnsConversation is also false for a conversation that does not exist.
func OwnsConversation(ctx context.Context, tx pgx.Tx, u model.User, id uuid.UUID) (ok bool, err error) {
	err = tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM conversations WHERE tenant_id = $1 AND id = $2 AND user_id = $3)", u.TenantID, id, u.ID).Scan(&ok)
	return ok, err
}

const messageColumns = "id, question, standalone, answer, status, degraded, context_documents, citations, created_at"

func scanMessage(row pgx.CollectableRow) (m model.Message, err error) {
	var citations []byte
	if err = row.Scan(&m.ID, &m.Question, &m.Standalone, &m.Answer, &m.Status, &m.Degraded, &m.ContextDocuments, &citations, &m.CreatedAt); err != nil {
		return m, err
	}
	return m, json.Unmarshal(citations, &m.Citations)
}

// Messages lists newest first. The caller must check the context documents before showing an answer.
func Messages(ctx context.Context, tx pgx.Tx, u model.User, conversation, before uuid.UUID, limit int) ([]model.Message, error) {
	rows, err := tx.Query(ctx, "SELECT "+messageColumns+" FROM messages WHERE tenant_id = $1 AND conversation_id = $2 AND user_id = $3 AND id < $4 ORDER BY id DESC LIMIT $5",
		u.TenantID, conversation, u.ID, before, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanMessage)
}

func Conversations(ctx context.Context, tx pgx.Tx, u model.User, before uuid.UUID, limit int) ([]model.Conversation, error) {
	rows, err := tx.Query(ctx, "SELECT id, title, created_at, updated_at FROM conversations WHERE tenant_id = $1 AND user_id = $2 AND id < $3 ORDER BY id DESC LIMIT $4", u.TenantID, u.ID, before, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[model.Conversation])
}

// SaveMessage stores a finished turn and creates its conversation when needed. The text is left out
// when one of its documents was deleted while the answer was written.
func SaveMessage(ctx context.Context, tx pgx.Tx, u model.User, conversation uuid.UUID, title string, m model.Message, traceID string) error {
	citations, err := json.Marshal(m.Citations)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO conversations (tenant_id, id, user_id, title) VALUES ($1, $2, $3, $4)
		ON CONFLICT (tenant_id, id) DO UPDATE SET updated_at = now()`, u.TenantID, conversation, u.ID, title); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO messages (tenant_id, id, conversation_id, user_id, question, standalone, answer, status, degraded, context_documents, citations, trace_id)
		SELECT $1, $2, $3, $4, $5, $6, CASE WHEN gone THEN '' ELSE $7::text END, $8, $9, $10::uuid[], CASE WHEN gone THEN '[]' ELSE $11::jsonb END, $12
		FROM (SELECT EXISTS (SELECT 1 FROM documents WHERE tenant_id = $1 AND id = ANY($10::uuid[]) AND deleted_at IS NOT NULL) AS gone) x`, u.TenantID, m.ID, conversation, u.ID, m.Question, m.Standalone, m.Answer, m.Status, m.Degraded, m.ContextDocuments, citations, traceID)
	return err
}

// SaveTrace stores IDs, ranks and times. It must never hold text.
func SaveTrace(ctx context.Context, tx pgx.Tx, u model.User, id uuid.UUID, traceID string, detail map[string]any) error {
	_, err := tx.Exec(ctx, "INSERT INTO retrieval_traces (tenant_id, id, trace_id, user_id, detail, created_at) VALUES ($1, $2, $3, $4, $5, now())", u.TenantID, id, traceID, u.ID, detail)
	return err
}

func SaveUsage(ctx context.Context, tx pgx.Tx, u model.User, id uuid.UUID, llmModel string, input, output int, paise int64) error {
	_, err := tx.Exec(ctx, "INSERT INTO llm_usage (tenant_id, id, user_id, model, input_tokens, output_tokens, cost_paise, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, now())", u.TenantID, id, u.ID, llmModel, input, output, paise)
	return err
}

// SaveFeedback reports false when the message is not the user's own.
func SaveFeedback(ctx context.Context, tx pgx.Tx, u model.User, message uuid.UUID, rating int16, comment string) (bool, error) {
	tag, err := tx.Exec(ctx, `INSERT INTO feedback (tenant_id, message_id, user_id, rating, comment)
		SELECT tenant_id, id, user_id, $4, $5 FROM messages WHERE tenant_id = $1 AND id = $2 AND user_id = $3
		ON CONFLICT (tenant_id, message_id, user_id) DO UPDATE SET rating = excluded.rating, comment = excluded.comment, triage = 'new', created_at = now()`, u.TenantID, message, u.ID, rating, comment)
	return tag.RowsAffected() == 1, err
}

// ExternalLimit returns the tenant's own limit for text that may go to an outside model, if set.
func ExternalLimit(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) (limit *int16, err error) {
	err = tx.QueryRow(ctx, "SELECT external_llm_max_class FROM tenants WHERE id = $1", tenant).Scan(&limit)
	return limit, err
}
