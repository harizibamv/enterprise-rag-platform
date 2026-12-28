// Package repository holds the SQL. Every function takes a transaction that the caller has
// already limited to one tenant.
package repository

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"enterprise-rag-platform/backend/internal/lib/telemetry"
	"enterprise-rag-platform/backend/internal/model"
)

// TenantByExternalID returns pgx.ErrNoRows for an unknown organisation.
func TenantByExternalID(ctx context.Context, tx pgx.Tx, external string) (id uuid.UUID, err error) {
	err = tx.QueryRow(ctx, "SELECT id FROM tenants WHERE external_id = $1", external).Scan(&id)
	return id, err
}

// LoadUser reads a user with current groups. active is false for a deactivated user.
func LoadUser(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, subject string) (u model.User, active bool, err error) {
	u.TenantID = tenant
	err = tx.QueryRow(ctx, `SELECT u.id, u.role, u.clearance, u.active,
			ARRAY(SELECT m.group_id FROM group_members m WHERE m.tenant_id = u.tenant_id AND m.user_id = u.id ORDER BY 1)
		FROM users u WHERE u.tenant_id = $1 AND u.subject = $2`, tenant, subject).
		Scan(&u.ID, &u.Role, &u.Clearance, &active, &u.Groups)
	return u, active, err
}

// CreateUser adds a user on their first request. A concurrent first request is harmless.
func CreateUser(ctx context.Context, tx pgx.Tx, tenant, id uuid.UUID, subject string) error {
	_, err := tx.Exec(ctx, "INSERT INTO users (tenant_id, id, subject) VALUES ($1, $2, $3) ON CONFLICT (tenant_id, subject) DO NOTHING", tenant, id, subject)
	return err
}

func UserExists(ctx context.Context, tx pgx.Tx, tenant, id uuid.UUID) (ok bool, err error) {
	err = tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM users WHERE tenant_id = $1 AND id = $2)", tenant, id).Scan(&ok)
	return ok, err
}

func AddMember(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, group string, user uuid.UUID) error {
	if _, err := tx.Exec(ctx, "INSERT INTO groups (tenant_id, id) VALUES ($1, $2) ON CONFLICT DO NOTHING", tenant, group); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, "INSERT INTO group_members (tenant_id, group_id, user_id) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING", tenant, group, user)
	return err
}

func RemoveMember(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, group string, user uuid.UUID) error {
	_, err := tx.Exec(ctx, "DELETE FROM group_members WHERE tenant_id = $1 AND group_id = $2 AND user_id = $3", tenant, group, user)
	return err
}

// ReadableACLSets compiles a user's identity into the ACL sets they may read.
func ReadableACLSets(ctx context.Context, tx pgx.Tx, u model.User) ([]int64, error) {
	rows, err := tx.Query(ctx, "SELECT id FROM acl_sets WHERE tenant_id = $1 AND principals && $2 ORDER BY id", u.TenantID, u.Principals())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// UnknownPrincipals returns the groups and users in the list that do not exist.
func UnknownPrincipals(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, principals []string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT p FROM unnest($2::text[]) p WHERE p <> 'org:all'
		AND NOT EXISTS (SELECT 1 FROM groups g WHERE g.tenant_id = $1 AND 'grp:' || g.id = p)
		AND NOT EXISTS (SELECT 1 FROM users u WHERE u.tenant_id = $1 AND 'usr:' || u.id::text = p)`, tenant, principals)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// EnsureACLSet returns the ID of the set with exactly these normalised principals.
func EnsureACLSet(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, principals []string) (id int64, err error) {
	hash := sha256.Sum256([]byte(strings.Join(principals, "\n")))
	if _, err = tx.Exec(ctx, "INSERT INTO acl_sets (tenant_id, principals, hash) VALUES ($1, $2, $3) ON CONFLICT (tenant_id, hash) DO NOTHING", tenant, principals, hash[:]); err != nil {
		return 0, err
	}
	err = tx.QueryRow(ctx, "SELECT id FROM acl_sets WHERE tenant_id = $1 AND hash = $2", tenant, hash[:]).Scan(&id)
	return id, err
}

// EnsureSource returns the source with this name, creating it when needed.
func EnsureSource(ctx context.Context, tx pgx.Tx, tenant, id uuid.UUID, kind, name string) (found uuid.UUID, err error) {
	if _, err = tx.Exec(ctx, "INSERT INTO sources (tenant_id, id, kind, name) VALUES ($1, $2, $3, $4) ON CONFLICT (tenant_id, name) DO NOTHING", tenant, id, kind, name); err != nil {
		return uuid.Nil, err
	}
	err = tx.QueryRow(ctx, "SELECT id FROM sources WHERE tenant_id = $1 AND name = $2", tenant, name).Scan(&found)
	return found, err
}

type NewDocument struct {
	ID, Source     uuid.UUID
	SourceItem     string
	Title          string
	ACLSet         int64
	Classification int16
	CreatedBy      *uuid.UUID
}

func InsertDocument(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, d NewDocument) error {
	_, err := tx.Exec(ctx, `INSERT INTO documents (tenant_id, id, source_id, source_item_id, title, acl_set_id, classification, created_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, tenant, d.ID, d.Source, d.SourceItem, d.Title, d.ACLSet, d.Classification, d.CreatedBy)
	return err
}

// LatestHash returns the newest version's content hash and state. The caller holds the document lock.
func LatestHash(ctx context.Context, tx pgx.Tx, tenant, document uuid.UUID) (version int, hash []byte, state string, err error) {
	err = tx.QueryRow(ctx, `SELECT version, content_hash, state FROM document_versions
		WHERE tenant_id = $1 AND document_id = $2 ORDER BY version DESC LIMIT 1`, tenant, document).Scan(&version, &hash, &state)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, "", nil
	}
	return version, hash, state, err
}

type NewVersion struct {
	Document uuid.UUID
	Hash     []byte
	BlobKey  string
	Filename string
	Size     int64
}

// AddVersion records the next version and queues its processing. The caller holds the document lock.
func AddVersion(ctx context.Context, tx pgx.Tx, tenant uuid.UUID, v NewVersion) (version int, err error) {
	err = tx.QueryRow(ctx, "UPDATE documents SET latest_version = latest_version + 1, updated_at = now() WHERE tenant_id = $1 AND id = $2 RETURNING latest_version", tenant, v.Document).Scan(&version)
	if err != nil {
		return 0, err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO document_versions (tenant_id, document_id, version, content_hash, blob_key, filename, size_bytes, state, trace_parent)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, tenant, v.Document, version, v.Hash, v.BlobKey, v.Filename, v.Size, model.StateDiscovered, telemetry.Inject(ctx)); err != nil {
		return 0, err
	}
	return version, Enqueue(ctx, tx, model.QueueIngest, model.TopicIngest, model.Task{TenantID: tenant, DocumentID: v.Document, Version: version}, time.Time{})
}

const documentColumns = `d.id, d.title, d.classification, d.active_version, d.latest_version, v.state, v.error_code, d.created_at, d.updated_at, d.created_by`

const documentFrom = ` FROM documents d JOIN document_versions v ON v.tenant_id = d.tenant_id AND v.document_id = d.id AND v.version = d.latest_version
	WHERE d.tenant_id = $1 AND d.acl_set_id = ANY($2) AND d.classification <= $3 AND d.deleted_at IS NULL`

func scanDocument(row pgx.CollectableRow) (d model.Document, err error) {
	err = row.Scan(&d.ID, &d.Title, &d.Classification, &d.ActiveVersion, &d.LatestVersion, &d.State, &d.ErrorCode, &d.CreatedAt, &d.UpdatedAt, &d.CreatedBy)
	return d, err
}

// ReadableDocument returns pgx.ErrNoRows both for a missing and for a forbidden document.
// With lock set, the document row stays locked until the transaction ends.
func ReadableDocument(ctx context.Context, tx pgx.Tx, u model.User, sets []int64, id uuid.UUID, lock bool) (model.Document, error) {
	q := "SELECT " + documentColumns + documentFrom + " AND d.id = $4"
	if lock {
		q += " FOR UPDATE OF d"
	}
	rows, err := tx.Query(ctx, q, u.TenantID, sets, u.Clearance, id)
	if err != nil {
		return model.Document{}, err
	}
	return pgx.CollectExactlyOneRow(rows, scanDocument)
}

// ReadableDocuments lists newest first. before is exclusive; uuid.Max starts at the top.
func ReadableDocuments(ctx context.Context, tx pgx.Tx, u model.User, sets []int64, before uuid.UUID, limit int) ([]model.Document, error) {
	rows, err := tx.Query(ctx, "SELECT "+documentColumns+documentFrom+" AND d.id < $4 ORDER BY d.id DESC LIMIT $5", u.TenantID, sets, u.Clearance, before, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanDocument)
}

func VersionBlob(ctx context.Context, tx pgx.Tx, tenant, document uuid.UUID, version int) (key, filename string, err error) {
	err = tx.QueryRow(ctx, "SELECT blob_key, filename FROM document_versions WHERE tenant_id = $1 AND document_id = $2 AND version = $3 AND state <> 'DELETED'", tenant, document, version).Scan(&key, &filename)
	return key, filename, err
}

// SetACL changes the authoritative permission. Checks 2 and 3 obey it at once; the queued task updates the index.
func SetACL(ctx context.Context, tx pgx.Tx, tenant, document uuid.UUID, set int64, classification int16) error {
	if _, err := tx.Exec(ctx, "UPDATE documents SET acl_set_id = $3, classification = $4, acl_changed_at = now(), updated_at = now() WHERE tenant_id = $1 AND id = $2", tenant, document, set, classification); err != nil {
		return err
	}
	return Enqueue(ctx, tx, model.QueueCritical, model.TopicPropagate, model.Task{TenantID: tenant, DocumentID: document}, time.Time{})
}

// DeleteDocument removes a document from every index in this transaction and queues blob removal.
func DeleteDocument(ctx context.Context, tx pgx.Tx, tenant, document uuid.UUID) error {
	for _, q := range []string{
		"UPDATE documents SET deleted_at = now(), updated_at = now(), active_version = NULL WHERE tenant_id = $1 AND id = $2",
		"UPDATE document_versions SET state = 'DELETED', updated_at = now() WHERE tenant_id = $1 AND document_id = $2",
		"DELETE FROM search_entries WHERE tenant_id = $1 AND document_id = $2",
		"DELETE FROM chunks WHERE tenant_id = $1 AND document_id = $2",
	} {
		if _, err := tx.Exec(ctx, q, tenant, document); err != nil {
			return err
		}
	}
	return Enqueue(ctx, tx, model.QueueCritical, model.TopicDelete, model.Task{TenantID: tenant, DocumentID: document}, time.Time{})
}

// Enqueue writes to the outbox. The message exists only if the surrounding transaction commits.
func Enqueue(ctx context.Context, tx pgx.Tx, queue, topic string, task model.Task, runAt time.Time) error {
	task.Schema = 1
	if task.TraceParent == "" {
		task.TraceParent = telemetry.Inject(ctx)
	}
	payload, err := json.Marshal(task)
	if err != nil {
		return fmt.Errorf("encode task: %w", err)
	}
	var at *time.Time
	if !runAt.IsZero() {
		at = &runAt
	}
	_, err = tx.Exec(ctx, "INSERT INTO outbox (tenant_id, queue, topic, payload, run_at) VALUES ($1, $2, $3, $4, coalesce($5, now()))", task.TenantID, queue, topic, payload, at)
	return err
}

// ClaimOutbox locks undispatched messages, so several relays can run at once. PostgreSQL computes the
// delay, because comparing its times with another machine's clock would hold back work that is due.
func ClaimOutbox(ctx context.Context, tx pgx.Tx, limit int) ([]model.OutboxMessage, error) {
	rows, err := tx.Query(ctx, "SELECT id, key, queue, topic, payload, greatest(run_at - now(), interval '0') FROM outbox WHERE dispatched_at IS NULL ORDER BY id LIMIT $1 FOR UPDATE SKIP LOCKED", limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[model.OutboxMessage])
}

func MarkDispatched(ctx context.Context, tx pgx.Tx, ids []int64) error {
	_, err := tx.Exec(ctx, "UPDATE outbox SET dispatched_at = now() WHERE id = ANY($1)", ids)
	return err
}

func OutboxStats(ctx context.Context, tx pgx.Tx) (pending int64, oldest time.Duration, err error) {
	var seconds float64
	err = tx.QueryRow(ctx, "SELECT count(*), coalesce(extract(epoch FROM now() - min(created_at)), 0)::float8 FROM outbox WHERE dispatched_at IS NULL").Scan(&pending, &seconds)
	return pending, time.Duration(seconds * float64(time.Second)), err
}

// Audit records who did what. Details hold IDs and settings, never document text.
func Audit(ctx context.Context, tx pgx.Tx, u model.User, id uuid.UUID, action, target string, detail map[string]any) error {
	if detail == nil {
		detail = map[string]any{}
	}
	_, err := tx.Exec(ctx, "INSERT INTO audit_events (tenant_id, id, actor, action, target, detail, created_at) VALUES ($1, $2, $3, $4, $5, $6, now())", u.TenantID, id, "usr:"+u.ID.String(), action, target, detail)
	return err
}

// ErrKeyReused means that an idempotency key was sent again with a different request.
var ErrKeyReused = errors.New("idempotency key reused")

// ClaimIdempotencyKey serialises requests with the same key and returns the stored response, if any.
func ClaimIdempotencyKey(ctx context.Context, tx pgx.Tx, u model.User, key string, requestHash []byte) (response []byte, err error) {
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", u.TenantID.String()+u.ID.String()+key); err != nil {
		return nil, err
	}
	var stored []byte
	err = tx.QueryRow(ctx, "SELECT request_hash, response FROM idempotency_keys WHERE tenant_id = $1 AND user_id = $2 AND key = $3", u.TenantID, u.ID, key).Scan(&stored, &response)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err == nil && string(stored) != string(requestHash) {
		return nil, ErrKeyReused
	}
	return response, err
}

func SaveIdempotencyKey(ctx context.Context, tx pgx.Tx, u model.User, key string, requestHash, response []byte) error {
	_, err := tx.Exec(ctx, "INSERT INTO idempotency_keys (tenant_id, user_id, key, request_hash, response) VALUES ($1, $2, $3, $4, $5)", u.TenantID, u.ID, key, requestHash, json.RawMessage(response))
	return err
}
