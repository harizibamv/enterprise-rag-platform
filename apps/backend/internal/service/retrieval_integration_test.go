//go:build integration

package service_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/corpus"
	"enterprise-rag-platform/backend/internal/lib/embed"
	"enterprise-rag-platform/backend/internal/lib/rerank"
	"enterprise-rag-platform/backend/internal/lib/telemetry"
	"enterprise-rag-platform/backend/internal/model"
	"enterprise-rag-platform/backend/internal/repository"
	"enterprise-rag-platform/backend/internal/service"
)

// spy records everything the reranker receives, and can fail.
type spy struct {
	mu   sync.Mutex
	seen []string
	err  error
}

func (s *spy) Name() string { return "spy" }
func (s *spy) Rerank(ctx context.Context, q string, texts []string) ([]float64, error) {
	s.mu.Lock()
	s.seen = append(s.seen, texts...)
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return rerank.Fake{}.Rerank(ctx, q, texts)
}

// between runs a function after the search and before the text is loaded.
type between struct {
	service.Index
	then func()
}

func (b *between) Search(ctx context.Context, q service.SearchQuery) (v, k []repository.Hit, ve, ke error) {
	v, k, ve, ke = b.Index.Search(ctx, q)
	if b.then != nil {
		b.then()
	}
	return v, k, ve, ke
}

func (r *rig) index(cfg config.Retrieval) *service.PostgresIndex {
	return &service.PostgresIndex{DB: r.db, Config: cfg, Metrics: telemetry.NewMetrics(), Now: time.Now}
}

func (r *rig) retriever(index service.Index, cfg config.Retrieval, rr rerank.Reranker) *service.Retriever {
	return service.NewRetriever(r.db, index, embed.NewRegistry(r.embed, embed.NewFake("v2")), rr, cfg, telemetry.NewMetrics(), time.Now)
}

func (r *rig) person(name string, clearance int16, groups ...string) model.User {
	r.t.Helper()
	u := model.User{TenantID: r.tenant.ID, ID: uuid.New(), Role: "member", Clearance: clearance, Groups: groups}
	r.exec("INSERT INTO users (tenant_id, id, subject, clearance) VALUES ($1, $2, $3, $4)", u.TenantID, u.ID, name, clearance)
	for _, g := range groups {
		r.exec("INSERT INTO groups VALUES ($1, $2) ON CONFLICT DO NOTHING", u.TenantID, g)
		r.exec("INSERT INTO group_members VALUES ($1, $2, $3)", u.TenantID, g, u.ID)
	}
	return u
}

func (r *rig) corpus() (docs []corpus.Doc, questions []corpus.Question) {
	r.t.Helper()
	docs, questions = corpus.Generate()
	require.NoError(r.t, corpus.Write(filepath.Join(r.root, r.tenant.External), docs))
	for name, p := range corpus.Personas {
		r.person(name, p.Clearance, p.Groups...)
	}
	r.mustSync()
	r.drain(1)
	return docs, questions
}

// Retrieval quality with the fakes. The floors are below today's values, so they catch a
// regression. They say nothing about real semantic search.
func TestR1_EvaluationHasNoLeaksAndKeepsQuality(t *testing.T) {
	r := newRig(t)
	var second int64
	require.NoError(t, r.owner.QueryRow(t.Context(), "SELECT create_generation('fake-hash', 'v1', 384, 'fixed-v1')").Scan(&second))
	_, questions := r.corpus()
	cfg := config.Default().Retrieval
	eval := &service.Evaluator{DB: r.db, Tenant: r.tenant.ID, Retriever: r.retriever(r.index(cfg), cfg, rerank.Fake{})}
	for _, generation := range []int64{0, second} {
		for _, m := range service.Methods {
			m.Opt.Generation = generation
			s, err := eval.Retrieval(t.Context(), questions, m.Name, m.Opt)
			require.NoError(t, err)
			t.Logf("%-14s %-13s recall %.3f mrr %.3f p50 %v p95 %v by type %v missed %v", s.Strategy, m.Name, s.Recall, s.MRR, s.P50, s.P95, s.ByType, s.Missed)
			require.Zero(t, s.Leaks)
			require.Zero(t, s.Degraded)
			if m.Name == "hybrid" || m.Name == "hybrid+rerank" {
				require.GreaterOrEqual(t, s.Recall, 0.85)
				require.GreaterOrEqual(t, s.MRR, 0.6)
			}
		}
	}
}

// Random permissions compared with the simple reference rule, for both vector plans.
func TestR1_FiltersMatchTheReferenceRule(t *testing.T) {
	r := newRig(t)
	rng := rand.New(rand.NewPCG(1, 2))
	groups := []string{"g0", "g1", "g2", "g3"}
	for _, g := range groups {
		r.exec("INSERT INTO groups VALUES ($1, $2)", r.tenant.ID, g)
	}
	r.exec("INSERT INTO group_members SELECT $1, id, $2 FROM groups WHERE id <> 'legal'", r.tenant.ID, r.user.ID)
	r.user.Groups = append(r.user.Groups, groups...)
	acls := map[uuid.UUID]model.ACL{}
	for i := range 40 {
		acl := model.ACL{Principals: []string{"usr:" + r.user.ID.String()}, Classification: int16(rng.IntN(4))}
		for _, p := range append([]string{"org:all"}, "grp:g0", "grp:g1", "grp:g2", "grp:g3") {
			if rng.IntN(5) == 0 {
				acl.Principals = append(acl.Principals, p)
			}
		}
		res, err := r.docs.Create(t.Context(), r.user, uuid.NewString(), service.Upload{Title: "T", Filename: "t.md", ACL: acl, Content: strings.NewReader(fmt.Sprintf("# Lantern\n\nLantern policy number %d.", i))})
		require.NoError(t, err)
		acls[res.DocumentID] = acl
	}
	r.drain(1)
	exact := config.Default().Retrieval
	hnsw := exact
	hnsw.ExactThreshold = 0
	for i := range 12 {
		var member []string
		for _, g := range groups {
			if rng.IntN(3) == 0 {
				member = append(member, g)
			}
		}
		u := r.person(fmt.Sprintf("p%d", i), int16(rng.IntN(4)), member...)
		want := map[uuid.UUID]bool{}
		for id, acl := range acls {
			if acl.Allows(u) {
				want[id] = true
			}
		}
		for _, cfg := range []config.Retrieval{exact, hnsw} {
			s := &spy{}
			for _, opt := range []service.SearchOptions{{SkipKeyword: true}, {SkipVector: true}, {}} {
				got, err := r.retriever(r.index(cfg), cfg, s).Retrieve(t.Context(), u, "lantern policy", opt)
				require.NoError(t, err)
				found := map[uuid.UUID]bool{}
				for _, p := range got.Passages {
					found[p.DocumentID] = true
				}
				require.Equal(t, want, found, "user %d, options %+v, threshold %d", i, opt, cfg.ExactThreshold)
				require.Zero(t, got.Dropped)
			}
		}
	}
}

// Access is removed after the search found the chunk. The reranker must not receive it.
func TestR1_AccessRemovedDuringRetrieval(t *testing.T) {
	r := newRig(t)
	secret := r.upload("# Contract\n\nThe zanzibar commission is 11 percent.") // grp:legal, confidential
	r.drain(1)
	lawyer := r.person("lawyer", 3, "legal")
	cfg := config.Default().Retrieval
	for name, change := range map[string]string{
		"group":     "DELETE FROM group_members WHERE user_id = '" + lawyer.ID.String() + "'",
		"clearance": "UPDATE users SET clearance = 1 WHERE id = '" + lawyer.ID.String() + "'",
		"inactive":  "UPDATE users SET active = false WHERE id = '" + lawyer.ID.String() + "'",
		"document":  "UPDATE documents SET classification = 3; UPDATE users SET clearance = 2 WHERE id = '" + lawyer.ID.String() + "'",
		"deleted":   "UPDATE documents SET deleted_at = now()",
	} {
		t.Run(name, func(t *testing.T) {
			s := &spy{}
			b := &between{Index: r.index(cfg)}
			search := func() service.Retrieved {
				got, err := r.retriever(b, cfg, s).Retrieve(t.Context(), lawyer, "zanzibar commission", service.SearchOptions{})
				require.NoError(t, err)
				return got
			}
			require.Len(t, search().Passages, 1)
			s.seen = nil
			b.then = func() { r.exec(change) }
			got := search()
			require.Empty(t, got.Passages)
			require.Equal(t, 1, got.Dropped)
			require.Empty(t, s.seen, "the reranker received restricted text")
			require.NotContains(t, fmt.Sprint(got.Explain()), "zanzibar")

			r.exec("UPDATE documents SET deleted_at = NULL, classification = 2 WHERE id = $1", secret)
			r.exec("UPDATE users SET clearance = 3, active = true WHERE id = $1", lawyer.ID)
			r.exec("INSERT INTO group_members VALUES ($1, 'legal', $2) ON CONFLICT DO NOTHING", r.tenant.ID, lawyer.ID)
		})
	}
}

func TestRetrievalFallbacks(t *testing.T) {
	r := newRig(t)
	id := r.upload("# Rule\n\nThe lantern limit is 100.")
	r.drain(1)
	cfg := config.Default().Retrieval
	boom := errors.New("refused")
	check := func(rr rerank.Reranker, opt service.SearchOptions, degraded ...string) {
		t.Helper()
		got, err := r.retriever(r.index(cfg), cfg, rr).Retrieve(t.Context(), r.user, "lantern limit", opt)
		require.NoError(t, err)
		require.Len(t, got.Passages, 1)
		require.Equal(t, id, got.Passages[0].DocumentID)
		require.Equal(t, degraded, got.Degraded)
	}
	check(rerank.Fake{}, service.SearchOptions{})
	check(&spy{err: boom}, service.SearchOptions{}, service.DegradedRerank)
	r.embed.fail.Store(&boom)
	check(rerank.Fake{}, service.SearchOptions{}, service.DegradedVector)
	_, err := r.retriever(r.index(cfg), cfg, nil).Retrieve(t.Context(), r.user, "lantern", service.SearchOptions{SkipKeyword: true})
	require.Error(t, err, "nothing could be searched")
}

// Another model has another vector space. Even with equal dimensions the two never mix.
func TestR8_GenerationsNeverMix(t *testing.T) {
	r := newRig(t)
	id := r.upload("# Rule\n\nThe lantern limit is 100.")
	r.drain(1)
	cfg := config.Default().Retrieval

	// The active generation belongs to a model that this process cannot run.
	r.exec("UPDATE index_generations SET model_version = 'v9'")
	got, err := r.retriever(r.index(cfg), cfg, nil).Retrieve(t.Context(), r.user, "lantern limit", service.SearchOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{service.DegradedVector}, got.Degraded, "no other embedder may stand in")
	require.Len(t, got.Passages, 1)
	r.exec("UPDATE index_generations SET model_version = 'v1'")

	_, err = r.owner.Exec(t.Context(), "UPDATE search_entries SET embedding = '[1,2,3]' WHERE document_id = $1", id)
	require.ErrorContains(t, err, "dims_match")

	// A second generation holds other vectors. A search opens only the one it names.
	var second int64
	require.NoError(t, r.owner.QueryRow(t.Context(), "SELECT create_generation('fake-hash', 'v2', 384, 'structure-v1')").Scan(&second))
	other := r.upload("# Rule\n\nThe lantern limit is 200.")
	r.ingest.Embedders = embed.NewRegistry(r.embed, embed.NewFake("v2"))
	r.drain(1)
	for generation, want := range map[int64][]uuid.UUID{0: {id, other}, second: {other}} {
		got, err := r.retriever(r.index(cfg), cfg, nil).Retrieve(t.Context(), r.user, "lantern limit", service.SearchOptions{SkipKeyword: true, Generation: generation})
		require.NoError(t, err)
		var ids []uuid.UUID
		for _, p := range got.Passages {
			ids = append(ids, p.DocumentID)
			require.Greater(t, p.Similarity, 0.5, "vectors of the same model")
		}
		require.ElementsMatch(t, want, ids)
	}
}

// Repeats the design spike on the pinned versions: which indexes are used, and whether a user with
// narrow access gets every row.
func TestSearchPlansOnPinnedVersions(t *testing.T) {
	r := newRig(t)
	ctx := t.Context()
	var g int64
	require.NoError(t, r.owner.QueryRow(ctx, "SELECT id FROM index_generations").Scan(&g))
	const rows, narrow, words = 4000, 30, 400
	set := func(principal string) (id int64) {
		require.NoError(t, r.owner.QueryRow(ctx, "INSERT INTO acl_sets (tenant_id, principals, hash) VALUES ($1, ARRAY[$2], $2::text::bytea) RETURNING id", r.tenant.ID, principal).Scan(&id))
		return id
	}
	wide, rare := set("org:all"), set("grp:rare")
	r.exec(fmt.Sprintf(`INSERT INTO search_entries (generation_id, tenant_id, chunk_id, document_id, version, acl_set_id, classification, embedding, tsv)
		SELECT %d, $1, 'c' || n, gen_random_uuid(), 1, CASE WHEN n <= %d THEN $3::bigint ELSE $2::bigint END, 0,
		       (SELECT array_agg(random() - 0.5) FROM generate_series(1, 384) WHERE n > 0)::real[]::halfvec(384),
		       to_tsvector('english', 'word' || n || ' common' || n %% %d) FROM generate_series(1, %d) n`, g, narrow, words, rows), r.tenant.ID, wide, rare)
	r.exec("ANALYZE search_entries")

	scans := func(kind string) (n int) {
		require.NoError(t, r.owner.QueryRow(ctx, "SELECT coalesce(sum(s.idx_scan), 0) FROM pg_stat_user_indexes s JOIN pg_index i ON i.indexrelid = s.indexrelid JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_am a ON a.oid = c.relam WHERE a.amname = $1", kind).Scan(&n))
		return n
	}
	gen := repository.Generation{ID: g, Info: embed.NewFake("v1").Info()}
	vector := embed.Normalise(slices.Repeat([]float32{0.3, -0.7, 0.2, 0.9}, 96))
	run := func(sets []int64, fn func(context.Context, pgx.Tx, repository.Filter) ([]repository.Hit, error)) (out []repository.Hit) {
		require.NoError(t, r.db.InTenant(ctx, r.tenant.ID, func(tx pgx.Tx) (err error) {
			if out, err = fn(ctx, tx, repository.Filter{TenantID: r.tenant.ID, ACLSets: sets, Clearance: 3}); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, "SELECT pg_stat_force_next_flush()")
			return err
		}))
		return out
	}
	hnsw := func(ctx context.Context, tx pgx.Tx, f repository.Filter) ([]repository.Hit, error) {
		return repository.SearchHNSW(ctx, tx, gen, f, vector, 50, 100)
	}
	exact := func(ctx context.Context, tx pgx.Tx, f repository.Filter) ([]repository.Hit, error) {
		return repository.SearchExact(ctx, tx, gen, f, vector, 50)
	}

	before := scans("gin")
	require.Len(t, run([]int64{wide}, func(ctx context.Context, tx pgx.Tx, f repository.Filter) ([]repository.Hit, error) {
		return repository.SearchKeyword(ctx, tx, gen, f, []string{"common300"}, 50)
	}), rows/words)
	require.Greater(t, scans("gin"), before, "keyword search must use its index")

	before = scans("hnsw")
	approx := run([]int64{wide}, hnsw)
	require.Len(t, approx, 50)
	require.Greater(t, scans("hnsw"), before)
	before = scans("hnsw")
	truth := run([]int64{wide}, exact)
	require.Equal(t, before, scans("hnsw"), "exact search must not use the approximate index")
	shared := 0
	for _, h := range approx {
		if slices.ContainsFunc(truth, func(x repository.Hit) bool { return x.ChunkID == h.ChunkID }) {
			shared++
		}
	}
	require.Len(t, run([]int64{rare}, exact), narrow, "exact search finds every row a narrow user can read")
	t.Logf("HNSW recall against exact, random vectors: %d of 50. Narrow user: HNSW returned %d of %d.", shared, len(run([]int64{rare}, hnsw)), narrow)

	// Even when the threshold sends a narrow user to HNSW, the shortfall triggers an exact search.
	cfg := config.Default().Retrieval
	cfg.ExactThreshold = 0
	got, _, err, _ := r.index(cfg).Search(ctx, service.SearchQuery{Generation: gen, Filter: repository.Filter{TenantID: r.tenant.ID, ACLSets: []int64{rare}, Clearance: 3}, Vector: vector, Limit: 50})
	require.NoError(t, err)
	require.Len(t, got, narrow)
}
