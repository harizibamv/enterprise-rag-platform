//go:build integration

package service_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/corpus"
	"enterprise-rag-platform/backend/internal/database"
	"enterprise-rag-platform/backend/internal/lib/blob"
	"enterprise-rag-platform/backend/internal/lib/connector"
	"enterprise-rag-platform/backend/internal/lib/embed"
	"enterprise-rag-platform/backend/internal/lib/guard"
	"enterprise-rag-platform/backend/internal/lib/parse"
	"enterprise-rag-platform/backend/internal/lib/telemetry"
	"enterprise-rag-platform/backend/internal/model"
	"enterprise-rag-platform/backend/internal/repository"
	"enterprise-rag-platform/backend/internal/service"
	ragtest "enterprise-rag-platform/backend/internal/testing"
)

type switchable struct {
	embed.Embedder
	fail atomic.Pointer[error]
}

func (s *switchable) Embed(ctx context.Context, p embed.Purpose, texts []string) ([][]float32, error) {
	if err := s.fail.Load(); err != nil {
		return nil, *err
	}
	return s.Embedder.Embed(ctx, p, texts)
}

type rig struct {
	t      *testing.T
	db     *database.Database
	owner  *pgx.Conn
	ingest *service.Ingest
	docs   *service.Documents
	sync   *service.Sync
	embed  *switchable
	root   string
	tenant repository.Tenant
	user   model.User
}

func newRig(t *testing.T) *rig {
	db, owner, _ := ragtest.Database(t)
	blobs, err := blob.NewDisk(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = blobs.Close() })
	r := &rig{t: t, db: db, owner: owner, root: t.TempDir(), tenant: repository.Tenant{ID: uuid.New(), External: "kettleway"}, embed: &switchable{Embedder: embed.NewFake("v1")}}
	metrics := telemetry.NewMetrics()
	cfg := config.Default()
	cfg.Ingest.MaxAttempts = 3
	r.docs = service.NewDocuments(db, blobs)
	r.ingest = &service.Ingest{DB: db, Blobs: blobs, Parser: parse.Inline, Scanner: guard.TestFileScanner{}, Embedders: embed.NewRegistry(r.embed), Config: cfg.Ingest, Batch: 4, Metrics: metrics, Log: zerolog.Nop()}
	r.sync = &service.Sync{DB: db, Documents: r.docs, Metrics: metrics, Log: zerolog.Nop(), Connector: &connector.Folder{Root: r.root, MaxSize: 1 << 20, Now: time.Now}}
	r.exec("INSERT INTO tenants (id, external_id, name) VALUES ($1, $2, 'K')", r.tenant.ID, r.tenant.External)
	r.user = model.User{TenantID: r.tenant.ID, ID: uuid.New(), Role: "admin", Clearance: 3, Groups: []string{"legal"}}
	r.exec("INSERT INTO users (tenant_id, id, subject, role, clearance) VALUES ($1, $2, 'admin', 'admin', 3)", r.tenant.ID, r.user.ID)
	r.exec("INSERT INTO groups VALUES ($1, 'legal')", r.tenant.ID)
	r.exec("INSERT INTO group_members VALUES ($1, 'legal', $2)", r.tenant.ID, r.user.ID)
	require.NoError(t, os.MkdirAll(filepath.Join(r.root, r.tenant.External), 0o750))
	return r
}

func (r *rig) exec(q string, args ...any) {
	r.t.Helper()
	_, err := r.owner.Exec(r.t.Context(), q, args...)
	require.NoError(r.t, err)
}

func (r *rig) count(q string, args ...any) (n int) {
	r.t.Helper()
	require.NoError(r.t, r.owner.QueryRow(r.t.Context(), q, args...).Scan(&n))
	return n
}

// step takes everything out of the outbox once, ignoring delays, and handles it copies times at once
// in random order.
func (r *rig) step(copies int) int {
	var messages []model.OutboxMessage
	require.NoError(r.t, r.db.InSystem(r.t.Context(), func(tx pgx.Tx) (err error) {
		if messages, err = repository.ClaimOutbox(r.t.Context(), tx, 1000); err != nil {
			return err
		}
		ids := make([]int64, len(messages))
		for i, m := range messages {
			ids[i] = m.ID
		}
		return repository.MarkDispatched(r.t.Context(), tx, ids)
	}))
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	for _, i := range rand.Perm(len(messages) * copies) {
		m := messages[i%len(messages)]
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			var task model.Task
			if err := errors.Join(json.Unmarshal(m.Payload, &task), r.ingest.Handle(r.t.Context(), m.Topic, task)); err != nil {
				r.t.Error(err)
			}
		})
	}
	wg.Wait()
	return len(messages)
}

func (r *rig) drain(copies int) {
	for range 60 {
		if r.step(copies) == 0 {
			return
		}
	}
	r.t.Fatal("the outbox never became empty")
}

func (r *rig) write(name, content string) {
	file := filepath.Join(r.root, r.tenant.External, filepath.FromSlash(name))
	require.NoError(r.t, os.MkdirAll(filepath.Dir(file), 0o750))
	require.NoError(r.t, os.WriteFile(file, []byte(content), 0o600))
}

func (r *rig) remove(name string) {
	require.NoError(r.t, os.RemoveAll(filepath.Join(r.root, r.tenant.External, filepath.FromSlash(name))))
}

func (r *rig) mustSync() service.SyncResult {
	r.t.Helper()
	res, err := r.sync.Run(r.t.Context(), r.tenant)
	require.NoError(r.t, err)
	return res
}

func (r *rig) upload(content string) uuid.UUID {
	r.t.Helper()
	res, err := r.docs.Create(r.t.Context(), r.user, uuid.NewString(), service.Upload{Title: "T", Filename: "t.md", ACL: model.ACL{Principals: []string{"grp:legal"}, Classification: 2}, Content: bytes.NewReader([]byte(content))})
	require.NoError(r.t, err)
	return res.DocumentID
}

func (r *rig) version(id uuid.UUID, version int) (state, code string) {
	r.t.Helper()
	require.NoError(r.t, r.owner.QueryRow(r.t.Context(), "SELECT state, coalesce(error_code, '') FROM document_versions WHERE document_id = $1 AND version = $2", id, version).Scan(&state, &code))
	return state, code
}

func (r *rig) searchable(id uuid.UUID) (versions []int32) {
	r.t.Helper()
	require.NoError(r.t, r.owner.QueryRow(r.t.Context(), "SELECT coalesce(array_agg(DISTINCT version), '{}') FROM search_entries WHERE document_id = $1", id).Scan(&versions))
	return versions
}

const wantEntries = "SELECT count(*) FROM chunks c JOIN documents d ON d.id = c.document_id AND d.active_version = c.version WHERE c.suspicion < 2"

func TestCorpusIsIndexed(t *testing.T) {
	r := newRig(t)
	docs, _ := corpus.Generate()
	require.NoError(t, corpus.Write(filepath.Join(r.root, r.tenant.External), docs))
	res := r.mustSync()
	require.Equal(t, service.SyncResult{Created: len(docs)}, res)
	r.drain(1)
	require.Equal(t, len(docs), r.count("SELECT count(*) FROM document_versions WHERE state = 'INDEXED'"))
	require.Equal(t, r.count(wantEntries), r.count("SELECT count(*) FROM search_entries"))
	require.Positive(t, r.count("SELECT count(*) FROM chunks WHERE suspicion = 2"), "hostile chunks are kept but not searchable")
	require.Zero(t, r.count("SELECT count(*) FROM chunk_embeddings"), "the staging table is empty after publishing")
	require.Equal(t, 1, r.count("SELECT count(*) FROM documents WHERE title = 'Refund policy: Missing items'"))
	require.Equal(t, service.SyncResult{}, r.mustSync(), "a second sync changes nothing")
}

func TestR5_EveryTaskTwiceAndConcurrently(t *testing.T) {
	r := newRig(t)
	docs, _ := corpus.Generate()
	require.NoError(t, corpus.Write(filepath.Join(r.root, r.tenant.External), docs[:30]))
	r.mustSync()
	r.drain(3)
	require.Equal(t, 30, r.count("SELECT count(*) FROM document_versions WHERE state = 'INDEXED'"))
	require.Equal(t, 30, r.count("SELECT count(*) FROM document_versions"))
	want := 0
	for _, d := range docs[:30] {
		want += r.count("SELECT count(DISTINCT idx) FROM chunks c JOIN documents d ON d.id = c.document_id WHERE d.source_item_id = $1", d.Path)
	}
	require.Equal(t, want, r.count("SELECT count(*) FROM chunks"))
	require.Equal(t, r.count(wantEntries), r.count("SELECT count(*) FROM search_entries"))
}

func TestRetriesEndInDeadLetterAndOldVersionStaysLive(t *testing.T) {
	r := newRig(t)
	id := r.upload("# Rule\n\nThe limit is 100.")
	r.drain(1)
	require.Equal(t, []int32{1}, r.searchable(id))

	boom := errors.New("connection refused")
	r.embed.fail.Store(&boom)
	_, err := r.docs.Replace(t.Context(), r.user, id, "t.md", strings.NewReader("# Rule\n\nThe limit is 200."))
	require.NoError(t, err)
	for range 4 { // ingest, parse, chunk, first embedding attempt
		r.step(2)
	}
	state, code := r.version(id, 2)
	require.Equal(t, model.StateRetrying, state)
	require.Equal(t, "embedding_unavailable", code)
	require.Equal(t, 1, r.count("SELECT attempts FROM document_versions WHERE document_id = $1 AND version = 2", id), "a duplicate does not use up an attempt")
	r.drain(1)
	state, _ = r.version(id, 2)
	require.Equal(t, model.StateFailed, state)
	require.Equal(t, []int32{1}, r.searchable(id), "the old version stays searchable")

	page, err := r.docs.Failures(t.Context(), r.user, uuid.Max, 10)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	r.embed.fail.Store(nil)
	require.NoError(t, r.docs.Retry(t.Context(), r.user, id))
	r.drain(1)
	require.Equal(t, []int32{2}, r.searchable(id))
}

// markerScanner avoids the EICAR file on disk, because Windows Defender blocks reading it back.
type markerScanner struct{}

func (markerScanner) Infected(_ context.Context, data []byte) (bool, error) {
	return bytes.Contains(data, []byte("Infected")), nil
}

func TestPoisonDocumentsFailAtOnce(t *testing.T) {
	r := newRig(t)
	r.ingest.Scanner = markerScanner{}
	for content, want := range map[string]string{"\x00\x01": "unsupported_type", "%PDF-1.7": "type_mismatch", "   ": "empty", "# Infected\n\nx": "malware_detected"} {
		id := r.upload(content)
		r.drain(1)
		state, code := r.version(id, 1)
		require.Equal(t, model.StateFailed, state)
		require.Equal(t, want, code)
		require.Equal(t, 1, r.count("SELECT attempts FROM document_versions WHERE document_id = $1", id))
		require.Empty(t, r.searchable(id))
	}
}

func TestLateOlderVersionIsSuperseded(t *testing.T) {
	r := newRig(t)
	id := r.upload("# A\n\nOne.")
	_, err := r.docs.Replace(t.Context(), r.user, id, "t.md", strings.NewReader("# A\n\nTwo."))
	require.NoError(t, err)
	run := func(version int) {
		for _, topic := range []string{model.TopicIngest, model.TopicParse, model.TopicChunk, model.TopicEmbed, model.TopicPublish} {
			require.NoError(t, r.ingest.Handle(t.Context(), topic, model.Task{TenantID: r.tenant.ID, DocumentID: id, Version: version}))
		}
	}
	run(2)
	run(1)
	require.Equal(t, []int32{2}, r.searchable(id))
	state, _ := r.version(id, 1)
	require.Equal(t, model.StateSuperseded, state)
}

func TestSweepRestartsLostWork(t *testing.T) {
	r := newRig(t)
	id := r.upload("# A\n\nOne.")
	r.exec("DELETE FROM outbox") // Redis lost the queue after dispatch.
	require.NoError(t, r.ingest.Sweep(t.Context()))
	require.Zero(t, r.count("SELECT count(*) FROM outbox"), "recent work is left alone")
	r.exec("UPDATE document_versions SET updated_at = now() - interval '1 hour'")
	require.NoError(t, r.ingest.Sweep(t.Context()))
	require.NoError(t, r.ingest.Sweep(t.Context()))
	require.Equal(t, 1, r.count("SELECT count(*) FROM outbox"), "one restart, not one per sweep")
	r.drain(1)
	require.Equal(t, []int32{1}, r.searchable(id))
}

func TestFolderChangesAreApplied(t *testing.T) {
	r := newRig(t)
	r.write("_acl.yaml", "principals: [\"org:all\"]\nclassification: 0\n")
	r.write("legal/_acl.yaml", "principals: [\"grp:legal\"]\nclassification: 3\n")
	r.write("open.md", "# Open\n\nText.")
	r.write("legal/deal.md", "# Deal\n\nSecret.")
	r.write("notes.xlsx", "x")
	require.Equal(t, service.SyncResult{Created: 2, Skipped: 1}, r.mustSync())
	r.drain(1)
	acl := func(item string) (principals []string, class int) {
		require.NoError(t, r.owner.QueryRow(t.Context(), `SELECT a.principals, e.classification FROM search_entries e JOIN acl_sets a ON a.id = e.acl_set_id
			JOIN documents d ON d.id = e.document_id WHERE d.source_item_id = $1 LIMIT 1`, item).Scan(&principals, &class))
		return principals, class
	}
	p, c := acl("legal/deal.md")
	require.Equal(t, []string{"grp:legal"}, p)
	require.Equal(t, 3, c)

	r.write("open.md", "# Open\n\nChanged.")
	r.write("legal/_acl.yaml", "principals: [\"grp:legal\", \"grp:finance\"]\nclassification: 2\n")
	require.Equal(t, service.SyncResult{Updated: 1, Permissions: 1, Skipped: 1}, r.mustSync())
	r.drain(1)
	p, c = acl("legal/deal.md")
	require.Equal(t, []string{"grp:finance", "grp:legal"}, p)
	require.Equal(t, 2, c)

	r.remove("legal/deal.md")
	require.Equal(t, service.SyncResult{Deleted: 1, Skipped: 1}, r.mustSync())
	require.Zero(t, r.count("SELECT count(*) FROM search_entries e JOIN documents d ON d.id = e.document_id WHERE source_item_id = 'legal/deal.md'"))
	r.write("legal/deal.md", "# Deal\n\nSecret.")
	require.Equal(t, service.SyncResult{Created: 1, Skipped: 1}, r.mustSync(), "an item that returns is indexed again")
	r.drain(1)
	acl("legal/deal.md")
}

// A broken permission file hides its documents. It never opens them.
func TestR1_BrokenPermissionFileHidesDocuments(t *testing.T) {
	r := newRig(t)
	r.write("_acl.yaml", "principals: [\"org:all\"]\nclassification: 0\n")
	r.write("a.md", "# A\n\nText.")
	r.write("legal/_acl.yaml", "principals: [\"grp:legal\"]\nclassification: 3\n")
	r.write("legal/deal.md", "# Deal\n\nSecret.")
	r.mustSync()
	r.drain(1)
	for _, broken := range []string{"principals: [", "principals: [\"grp:legal\"]\n", "principals: []\nclassification: 1\n", "principals: [\"legal\"]\nclassification: 1\n"} {
		r.write("legal/_acl.yaml", broken)
		r.mustSync()
		r.drain(1)
		require.Equal(t, 1, r.count("SELECT count(DISTINCT document_id) FROM search_entries"), broken)
	}
}

func TestSuspiciousListingDeletesNothing(t *testing.T) {
	r := newRig(t)
	r.write("_acl.yaml", "principals: [\"org:all\"]\nclassification: 0\n")
	for i := range 12 {
		r.write(fmt.Sprintf("d%02d.md", i), fmt.Sprintf("# D%d\n\nText.", i))
	}
	r.mustSync()
	r.drain(1)
	live := func() int { return r.count("SELECT count(*) FROM documents WHERE deleted_at IS NULL") }

	for i := range 3 {
		r.remove(fmt.Sprintf("d%02d.md", i))
	}
	require.Equal(t, 3, r.mustSync().Deleted, "normal deletions work")
	for i := 3; i < 8; i++ {
		r.remove(fmt.Sprintf("d%02d.md", i))
	}
	_, err := r.sync.Run(t.Context(), r.tenant)
	require.ErrorIs(t, err, service.ErrSuspiciousListing)
	for i := 8; i < 12; i++ {
		r.remove(fmt.Sprintf("d%02d.md", i))
	}
	_, err = r.sync.Run(t.Context(), r.tenant)
	require.ErrorIs(t, err, service.ErrSuspiciousListing, "empty")
	require.NoError(t, os.RemoveAll(r.root))
	_, err = r.sync.Run(t.Context(), r.tenant)
	require.Error(t, err, "folder gone")
	require.Equal(t, 9, live())
	require.Equal(t, 1, r.count("SELECT count(*) FROM sources WHERE last_error = 'listing_failed'"))
}
