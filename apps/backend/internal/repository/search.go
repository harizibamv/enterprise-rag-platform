package repository

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"

	"enterprise-rag-platform/backend/internal/model"
)

// Hit is a search result. It has no text on purpose: text is loaded only by LoadPassages.
type Hit struct {
	ChunkID    string
	DocumentID uuid.UUID
	Version    int
	Score      float64
}

// Filter is check 1. It is compiled from the verified identity.
type Filter struct {
	TenantID  uuid.UUID
	ACLSets   []int64
	Clearance int16
}

// CountReadable counts the entries a filter can reach, and stops at limit.
func CountReadable(ctx context.Context, tx pgx.Tx, g Generation, f Filter, limit int) (n int, err error) {
	err = tx.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM (SELECT 1 FROM search_entries
		WHERE generation_id = %d AND tenant_id = $1 AND acl_set_id = ANY($2) AND classification <= $3 LIMIT $4) x`, g.ID),
		f.TenantID, f.ACLSets, f.Clearance, limit).Scan(&n)
	return n, err
}

// SearchExact compares the question with every readable entry. The materialised step keeps the
// planner away from HNSW, which can miss rows for a user with narrow access.
func SearchExact(ctx context.Context, tx pgx.Tx, g Generation, f Filter, vector []float32, limit int) ([]Hit, error) {
	return hits(tx.Query(ctx, fmt.Sprintf(`WITH near AS MATERIALIZED (
			SELECT chunk_id, document_id, version, embedding::halfvec(%[2]d) <=> $1::halfvec(%[2]d) AS distance FROM search_entries
			WHERE generation_id = %[1]d AND tenant_id = $2 AND acl_set_id = ANY($3) AND classification <= $4)
		SELECT chunk_id, document_id, version, 1 - distance FROM near ORDER BY distance, chunk_id LIMIT $5`, g.ID, g.Info.Dims),
		pgvector.NewHalfVector(vector), f.TenantID, f.ACLSets, f.Clearance, limit))
}

// SearchHNSW uses the approximate index and keeps scanning until enough readable rows are found
// or the scan limit is reached.
func SearchHNSW(ctx context.Context, tx pgx.Tx, g Generation, f Filter, vector []float32, limit, efSearch int) ([]Hit, error) {
	if _, err := tx.Exec(ctx, `SELECT set_config('hnsw.iterative_scan', 'strict_order', true), set_config('hnsw.ef_search', $1, true),
		set_config('plan_cache_mode', 'force_custom_plan', true)`, strconv.Itoa(efSearch)); err != nil {
		return nil, err
	}
	return hits(tx.Query(ctx, fmt.Sprintf(`SELECT chunk_id, document_id, version, 1 - (embedding::halfvec(%[2]d) <=> $1::halfvec(%[2]d)) FROM search_entries
		WHERE generation_id = %[1]d AND tenant_id = $2 AND acl_set_id = ANY($3) AND classification <= $4
		ORDER BY embedding::halfvec(%[2]d) <=> $1::halfvec(%[2]d) LIMIT $5`, g.ID, g.Info.Dims),
		pgvector.NewHalfVector(vector), f.TenantID, f.ACLSets, f.Clearance, limit))
}

// Lexemes returns the search words of a question, without stop words and endings.
func Lexemes(ctx context.Context, tx pgx.Tx, question string) (words []string, err error) {
	err = tx.QueryRow(ctx, "SELECT tsvector_to_array(to_tsvector('english', $1))", question).Scan(&words)
	return words, err
}

// CommonLexemes estimates how many chunks contain each common word.
func CommonLexemes(ctx context.Context, tx pgx.Tx, g Generation) (map[string]float64, error) {
	rows, err := tx.Query(ctx, "SELECT lexeme, chunks::float8 FROM common_lexemes($1)", g.ID)
	if err != nil {
		return nil, err
	}
	out := map[string]float64{}
	var word string
	var chunks float64
	_, err = pgx.ForEachRow(rows, []any{&word, &chunks}, func() error { out[word] = chunks; return nil })
	return out, err
}

// SearchKeyword matches any of the words and ranks by cover density (ts_rank_cd). This is not
// BM25: it does not know how rare a word is in the collection.
func SearchKeyword(ctx context.Context, tx pgx.Tx, g Generation, f Filter, words []string, limit int) ([]Hit, error) {
	if len(words) == 0 {
		return nil, nil
	}
	return hits(tx.Query(ctx, `SELECT s.chunk_id, s.document_id, s.version, s.score::float8
		FROM (SELECT string_agg('''' || replace(replace(w, '\', '\\'), '''', '''''') || '''', ' | ')::tsquery AS q FROM unnest($2::text[]) w) t, search_keyword($1, t.q, $3, $4, $5) s
		ORDER BY s.score DESC, s.chunk_id`, g.ID, words, f.ACLSets, f.Clearance, limit))
}

func hits(rows pgx.Rows, err error) ([]Hit, error) {
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Hit])
}

// Passage is chunk text that the user may read, with its source.
type Passage struct {
	ChunkID        string
	DocumentID     uuid.UUID
	Version        int
	Title          string
	Heading        string
	Text           string
	PageFrom       int
	PageTo         int
	Tokens         int
	Suspicion      int16
	Classification int16
	UpdatedAt      time.Time
	// Current is false when a newer version went live after the search.
	Current bool
}

// authorised is the authoritative permission check. It reads the user, their groups and the
// document again, so a permission removed after the search began still counts. $1 is the tenant
// and $2 the user.
const authorised = ` JOIN acl_sets a ON a.id = d.acl_set_id
	JOIN users u ON u.tenant_id = d.tenant_id AND u.id = $2 AND u.active
	WHERE d.tenant_id = $1 AND d.deleted_at IS NULL AND d.classification <= u.clearance
	  AND a.principals && (ARRAY['org:all', 'usr:' || u.id] || ARRAY(SELECT 'grp:' || m.group_id FROM group_members m WHERE m.tenant_id = u.tenant_id AND m.user_id = u.id))`

// LoadPassages is the only query that returns chunk text for questions. Unreadable chunks never
// leave the database.
func LoadPassages(ctx context.Context, tx pgx.Tx, u model.User, chunks []string) (map[string]Passage, error) {
	rows, err := tx.Query(ctx, `SELECT c.id, c.document_id, c.version, d.title, c.heading, c.text, c.page_from, c.page_to, c.tokens, c.suspicion,
			d.classification, d.updated_at, c.version = d.active_version
		FROM documents d JOIN chunks c ON c.tenant_id = d.tenant_id AND c.document_id = d.id AND c.id = ANY($3)`+authorised, u.TenantID, u.ID, chunks)
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Passage])
	out := make(map[string]Passage, len(all))
	for _, p := range all {
		out[p.ChunkID] = p
	}
	return out, err
}

// StillReadable returns which of these documents the user may read now.
func StillReadable(ctx context.Context, tx pgx.Tx, u model.User, documents []uuid.UUID) (map[uuid.UUID]bool, error) {
	rows, err := tx.Query(ctx, "SELECT d.id FROM documents d"+authorised+" AND d.id = ANY($3)", u.TenantID, u.ID, documents)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	out := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, err
}

// GenerationByID also finds a generation that is still being built, for evaluation.
func GenerationByID(ctx context.Context, tx pgx.Tx, id int64) (Generation, error) {
	all, err := LiveGenerations(ctx, tx)
	if err != nil {
		return Generation{}, err
	}
	for _, g := range all {
		if g.ID == id {
			return g, nil
		}
	}
	return Generation{}, pgx.ErrNoRows
}

var ErrNoGeneration = errors.New("no index generation is active")

func ActiveGeneration(ctx context.Context, tx pgx.Tx) (Generation, error) {
	all, err := LiveGenerations(ctx, tx)
	if err != nil {
		return Generation{}, err
	}
	if len(all) == 0 || !all[0].Active {
		return Generation{}, ErrNoGeneration
	}
	return all[0], nil
}

// DocumentItems maps live documents to their item in the source.
func DocumentItems(ctx context.Context, tx pgx.Tx, tenant uuid.UUID) (map[uuid.UUID]string, error) {
	rows, err := tx.Query(ctx, "SELECT id, source_item_id FROM documents WHERE tenant_id = $1 AND deleted_at IS NULL", tenant)
	if err != nil {
		return nil, err
	}
	out := map[uuid.UUID]string{}
	var id uuid.UUID
	var item string
	_, err = pgx.ForEachRow(rows, []any{&id, &item}, func() error { out[id] = item; return nil })
	return out, err
}
