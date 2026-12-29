package service

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/attribute"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/database"
	"enterprise-rag-platform/backend/internal/lib/breaker"
	"enterprise-rag-platform/backend/internal/lib/cache"
	"enterprise-rag-platform/backend/internal/lib/embed"
	"enterprise-rag-platform/backend/internal/lib/rerank"
	"enterprise-rag-platform/backend/internal/lib/telemetry"
	"enterprise-rag-platform/backend/internal/model"
	"enterprise-rag-platform/backend/internal/repository"
	"enterprise-rag-platform/backend/internal/sqlerr"
)

const (
	rrfK            = 60
	breakerFailures = 5
	breakerCooldown = 10 * time.Second
	countTTL        = time.Minute
	countEntries    = 10_000

	DegradedVector  = "vector"
	DegradedKeyword = "keyword"
	DegradedRerank  = "rerank"
)

// SearchQuery is one question for an Index. A nil Vector skips vector search and an empty Text
// skips keyword search.
type SearchQuery struct {
	Generation repository.Generation
	Filter     repository.Filter
	Text       string
	Vector     []float32
	Limit      int
}

// Index is the seam for another search engine. An implementation must apply the filter inside the
// search, return IDs and scores only, and read both lists from one consistent state.
type Index interface {
	Search(ctx context.Context, q SearchQuery) (vector, keyword []repository.Hit, vectorErr, keywordErr error)
}

// PostgresIndex searches pgvector and full-text indexes.
type PostgresIndex struct {
	DB      *database.Database
	Config  config.Retrieval
	Metrics *telemetry.Metrics
	Now     func() time.Time

	mu     sync.Mutex
	counts map[[32]byte]cachedCount
	words  map[int64]cachedWords
}

type cachedWords struct {
	chunks map[string]float64
	until  time.Time
}

type cachedCount struct {
	n     int
	until time.Time
}

func (p *PostgresIndex) Search(ctx context.Context, q SearchQuery) (vector, keyword []repository.Hit, vectorErr, keywordErr error) {
	byVector := func(ctx context.Context, tx pgx.Tx) (err error) {
		defer p.time("vector")()
		vector, err = p.vector(ctx, tx, q)
		return err
	}
	byKeyword := func(ctx context.Context, tx pgx.Tx) (err error) {
		defer p.time("keyword")()
		words, err := repository.Lexemes(ctx, tx, q.Text)
		if err != nil {
			return err
		}
		common, err := p.common(ctx, tx, q.Generation)
		if err != nil {
			return err
		}
		keyword, err = repository.SearchKeyword(ctx, tx, q.Generation, q.Filter, selective(words, common, p.Config.KeywordRows), q.Limit)
		return err
	}
	one := func(fn func(context.Context, pgx.Tx) error) error {
		return p.DB.InTenant(ctx, q.Filter.TenantID, func(tx pgx.Tx) error { return fn(ctx, tx) })
	}
	switch {
	case q.Vector != nil && q.Text != "":
		vectorErr, keywordErr = p.DB.InSharedSnapshot(ctx, q.Filter.TenantID, byVector, byKeyword)
	case q.Vector != nil:
		vectorErr = one(byVector)
	case q.Text != "":
		keywordErr = one(byKeyword)
	}
	return vector, keyword, vectorErr, keywordErr
}

func (p *PostgresIndex) time(stage string) func() {
	start := time.Now()
	return func() { p.Metrics.StageDuration.WithLabelValues(stage).Observe(time.Since(start).Seconds()) }
}

// vector chooses the plan. HNSW is used only for users who can read a large part of the index.
func (p *PostgresIndex) vector(ctx context.Context, tx pgx.Tx, q SearchQuery) ([]repository.Hit, error) {
	readable, err := p.readable(ctx, tx, q)
	if err != nil {
		return nil, err
	}
	if readable > p.Config.ExactThreshold {
		found, err := repository.SearchHNSW(ctx, tx, q.Generation, q.Filter, q.Vector, q.Limit, p.Config.EFSearch)
		if err != nil || len(found) >= q.Limit {
			p.Metrics.VectorPlan.WithLabelValues("hnsw").Inc()
			return found, err
		}
		p.Metrics.VectorShortfall.Inc() // Rows are missing, so search again without the index.
	}
	p.Metrics.VectorPlan.WithLabelValues("exact").Inc()
	return repository.SearchExact(ctx, tx, q.Generation, q.Filter, q.Vector, q.Limit)
}

// common returns how many chunks contain each common word. The numbers change slowly.
func (p *PostgresIndex) common(ctx context.Context, tx pgx.Tx, g repository.Generation) (map[string]float64, error) {
	p.mu.Lock()
	known, ok := p.words[g.ID]
	p.mu.Unlock()
	if ok && p.Now().Before(known.until) {
		return known.chunks, nil
	}
	chunks, err := repository.CommonLexemes(ctx, tx, g)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.words == nil {
		p.words = map[int64]cachedWords{}
	}
	p.words[g.ID] = cachedWords{chunks, p.Now().Add(wordsTTL)}
	return chunks, nil
}

// selective keeps the rarest words, as long as together they occur in at most limit chunks. The
// rarest word always stays. A small index is below the limit, so there every word counts.
func selective(words []string, common map[string]float64, limit int) []string {
	words = slices.Clone(words)
	slices.SortFunc(words, func(a, b string) int {
		return cmp.Or(cmp.Compare(common[a], common[b]), cmp.Compare(a, b))
	})
	sum := 0.0
	for i, w := range words {
		if sum += common[w]; i > 0 && sum > float64(limit) {
			return words[:i]
		}
	}
	return words
}

// readable is remembered for a minute. It only chooses a plan and never decides access.
func (p *PostgresIndex) readable(ctx context.Context, tx pgx.Tx, q SearchQuery) (int, error) {
	h := sha256.New()
	h.Write(q.Filter.TenantID[:])
	_ = binary.Write(h, binary.LittleEndian, append([]int64{q.Generation.ID, int64(q.Filter.Clearance)}, q.Filter.ACLSets...))
	key := [32]byte(h.Sum(nil))
	p.mu.Lock()
	known, ok := p.counts[key]
	p.mu.Unlock()
	if ok && p.Now().Before(known.until) {
		return known.n, nil
	}
	n, err := repository.CountReadable(ctx, tx, q.Generation, q.Filter, p.Config.ExactThreshold+1)
	if err != nil {
		return 0, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.counts == nil || len(p.counts) >= countEntries {
		p.counts = map[[32]byte]cachedCount{}
	}
	p.counts[key] = cachedCount{n, p.Now().Add(countTTL)}
	return n, nil
}

// Ranked is a passage with the evidence for its position.
type Ranked struct {
	repository.Passage
	VectorRank, KeywordRank int     // from 1; 0 means that this search did not find it
	Similarity              float64 // cosine
	Fused                   float64
	Rerank                  float64
}

type Retrieved struct {
	Passages   []Ranked
	Generation repository.Generation
	Degraded   []string
	Reranked   bool
	// Dropped counts candidates that check 2 removed.
	Dropped int
	Stages  map[string]time.Duration
}

// SearchOptions narrows the method, for evaluation. The zero value runs everything.
type SearchOptions struct {
	SkipVector, SkipKeyword, SkipRerank bool
	Generation                          int64
}

type Retriever struct {
	db        *database.Database
	index     Index
	embedders *embed.Registry
	reranker  rerank.Reranker
	cfg       config.Retrieval
	metrics   *telemetry.Metrics
	// Cache is optional.
	Cache *cache.Cache

	embedBreaker, rerankBreaker *breaker.Breaker
}

func NewRetriever(db *database.Database, index Index, embedders *embed.Registry, reranker rerank.Reranker, cfg config.Retrieval, m *telemetry.Metrics, now func() time.Time) *Retriever {
	return &Retriever{
		db: db, index: index, embedders: embedders, reranker: reranker, cfg: cfg, metrics: m,
		embedBreaker: breaker.New(breakerFailures, breakerCooldown, now), rerankBreaker: breaker.New(breakerFailures, breakerCooldown, now),
	}
}

// Retrieve returns the best readable passages, best first. A failed component is skipped and
// named in Degraded. It fails only when nothing could be searched.
func (r *Retriever) Retrieve(ctx context.Context, u model.User, question string, opt SearchOptions) (out Retrieved, err error) {
	ctx, span := telemetry.Start(ctx, "retrieve", attribute.String("tenant_id", u.TenantID.String()))
	defer func() { telemetry.End(span, err) }()
	out.Stages = map[string]time.Duration{}
	stage := func(name string) func() {
		start := time.Now()
		_, s := telemetry.Start(ctx, name)
		return func() {
			s.End()
			out.Stages[name] = time.Since(start)
			r.metrics.StageDuration.WithLabelValues(name).Observe(out.Stages[name].Seconds())
		}
	}
	degrade := func(component string, cause error) {
		out.Degraded = append(out.Degraded, component)
		r.metrics.Degraded.WithLabelValues(component).Inc()
		zerolog.Ctx(ctx).Warn().Str("component", component).Str("cause", sqlerr.Safe(cause)).Msg("question continues without a component")
	}

	filter := repository.Filter{TenantID: u.TenantID, Clearance: u.Clearance}
	done := stage("authorise")
	err = r.db.InTenant(ctx, u.TenantID, func(tx pgx.Tx) (err error) {
		if filter.ACLSets, err = repository.ReadableACLSets(ctx, tx, u); err != nil {
			return err
		}
		if opt.Generation != 0 {
			out.Generation, err = repository.GenerationByID(ctx, tx, opt.Generation)
		} else {
			out.Generation, err = repository.ActiveGeneration(ctx, tx)
		}
		return err
	})
	done()
	if err != nil {
		return out, err
	}

	q := SearchQuery{Generation: out.Generation, Filter: filter, Limit: r.cfg.TopK}
	if !opt.SkipKeyword {
		q.Text = question
	}
	if !opt.SkipVector {
		done = stage("embed")
		var cause error
		q.Vector, cause = r.embed(ctx, u.TenantID, out.Generation, question)
		done()
		if cause != nil {
			if ctx.Err() != nil {
				return out, ctx.Err()
			}
			degrade(DegradedVector, cause)
			if opt.SkipKeyword {
				return out, cause
			}
		}
	}

	done = stage("search")
	limited, cancel := context.WithTimeout(ctx, r.cfg.Timeout)
	vector, keyword, vectorErr, keywordErr := r.index.Search(limited, q)
	cancel()
	done()
	if ctx.Err() != nil {
		return out, ctx.Err()
	}
	ranVector, ranKeyword := q.Vector != nil && vectorErr == nil, q.Text != "" && keywordErr == nil
	if !ranVector && !ranKeyword {
		return out, fmt.Errorf("search failed: %w", errors.Join(vectorErr, keywordErr, errNothingSearched))
	}
	if vectorErr != nil {
		degrade(DegradedVector, vectorErr)
		vector = nil
	}
	if keywordErr != nil {
		degrade(DegradedKeyword, keywordErr)
		keyword = nil
	}
	fused := fuse(vector, keyword, r.cfg.FusedN)

	done = stage("load")
	ids := make([]string, len(fused))
	for i, f := range fused {
		ids[i] = f.ChunkID
	}
	var passages map[string]repository.Passage
	err = r.db.InTenant(ctx, u.TenantID, func(tx pgx.Tx) (err error) {
		passages, err = repository.LoadPassages(ctx, tx, u, ids)
		return err
	})
	done()
	if err != nil {
		return out, err
	}
	for _, f := range fused {
		p, ok := passages[f.ChunkID]
		if !ok {
			out.Dropped++
			continue
		}
		f.Passage = p
		f.Fused /= float64(1 + p.Suspicion)
		out.Passages = append(out.Passages, f)
	}
	r.metrics.AccessDropped.WithLabelValues("load").Add(float64(out.Dropped))
	slices.SortStableFunc(out.Passages, func(a, b Ranked) int { return cmp.Compare(b.Fused, a.Fused) })

	if r.reranker != nil && !opt.SkipRerank && len(out.Passages) > 0 {
		done = stage("rerank")
		cause := r.rerank(ctx, question, out.Passages)
		done()
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if out.Reranked = cause == nil; cause != nil {
			degrade(DegradedRerank, cause)
		}
	}
	return out, nil
}

// wordsTTL is the age at which word statistics are read again.
const wordsTTL = 5 * time.Minute

// vectorTTL is short because the queues share this Redis, which refuses writes when it is full.
const vectorTTL = time.Hour

var errNothingSearched = errors.New("no search method is available")

// embed keeps vectors for a while, because people repeat questions. The model is part of the key (R8).
func (r *Retriever) embed(ctx context.Context, tenant uuid.UUID, g repository.Generation, question string) (vector []float32, err error) {
	embedder, err := r.embedders.For(g.Info)
	if err != nil {
		return nil, err
	}
	key, err := cache.Key("vector", tenant, g.Info, question)
	if err != nil {
		return nil, err
	}
	if data, ok := r.Cache.Get(ctx, key); ok && json.Unmarshal(data, &vector) == nil && len(vector) == g.Info.Dims {
		r.metrics.Cache.WithLabelValues("vector", "hit").Inc()
		return vector, nil
	}
	r.metrics.Cache.WithLabelValues("vector", "miss").Inc()
	defer func() {
		if data, e := json.Marshal(vector); err == nil && e == nil {
			r.Cache.Set(ctx, key, data, vectorTTL, tenant)
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, r.cfg.Timeout)
	defer cancel()
	err = r.embedBreaker.Do(func() error {
		v, err := embedder.Embed(ctx, embed.Question, []string{question})
		if err == nil && len(v) != 1 {
			err = errors.New("embedder returned no vector")
		}
		if err == nil {
			vector = v[0]
		}
		return err
	})
	return vector, err
}

// rerank sorts in place. Flagged passages need a clearly better score to stay on top.
func (r *Retriever) rerank(ctx context.Context, question string, passages []Ranked) error {
	texts := make([]string, len(passages))
	for i, p := range passages {
		texts[i] = p.Title + "\n" + p.Heading + "\n" + p.Text
	}
	err := r.rerankBreaker.Do(func() error {
		scores, err := r.reranker.Rerank(ctx, question, texts)
		if err != nil {
			return err
		}
		if len(scores) != len(passages) {
			return errors.New("reranker returned the wrong number of scores")
		}
		for i, s := range scores {
			passages[i].Rerank = s / float64(1+passages[i].Suspicion)
		}
		return nil
	})
	if err == nil {
		slices.SortStableFunc(passages, func(a, b Ranked) int { return cmp.Compare(b.Rerank, a.Rerank) })
	}
	return err
}

// fuse is reciprocal rank fusion. It uses ranks only, because cosine similarity and keyword scores
// have different scales.
func fuse(vector, keyword []repository.Hit, limit int) []Ranked {
	all := map[string]*Ranked{}
	add := func(hits []repository.Hit, set func(*Ranked, int, float64)) {
		for i, h := range hits {
			f := all[h.ChunkID]
			if f == nil {
				f = &Ranked{Passage: repository.Passage{ChunkID: h.ChunkID, DocumentID: h.DocumentID, Version: h.Version}}
				all[h.ChunkID] = f
			}
			f.Fused += 1 / float64(rrfK+i+1)
			set(f, i+1, h.Score)
		}
	}
	add(vector, func(f *Ranked, rank int, score float64) { f.VectorRank, f.Similarity = rank, score })
	add(keyword, func(f *Ranked, rank int, _ float64) { f.KeywordRank = rank })
	out := make([]Ranked, 0, len(all))
	for _, f := range all {
		out = append(out, *f)
	}
	slices.SortFunc(out, func(a, b Ranked) int {
		return cmp.Or(cmp.Compare(b.Fused, a.Fused), strings.Compare(a.ChunkID, b.ChunkID))
	})
	return out[:min(limit, len(out))]
}

// Standalone turns a follow-up into a question that can be searched alone, by putting the earlier
// question in front. It is deliberately simple: no model call, and nothing from earlier answers,
// which could contain text that the user can no longer read.
func Standalone(question, previous string) string {
	if previous == "" {
		return question
	}
	words := strings.FieldsFunc(strings.ToLower(question), func(r rune) bool { return (r < 'a' || r > 'z') && r != '\'' })
	refers := len(embed.Words(question)) < 3
	for i, w := range words {
		switch w {
		case "it", "its", "that", "this", "those", "these", "they", "them", "their", "one", "same":
			refers = true
		case "and", "also", "then", "what's":
			refers = refers || i == 0
		}
	}
	if !refers {
		return question
	}
	return previous + " " + question
}

// Explain lists IDs, ranks and scores for the stored trace. It holds no text.
func (r Retrieved) Explain() map[string]any {
	type row struct {
		Chunk    string    `json:"chunk"`
		Document uuid.UUID `json:"document"`
		Vector   int       `json:"vector_rank,omitempty"`
		Keyword  int       `json:"keyword_rank,omitempty"`
		Fused    float64   `json:"fused"`
		Rerank   float64   `json:"rerank,omitempty"`
	}
	rows := make([]row, len(r.Passages))
	for i, p := range r.Passages {
		rows[i] = row{p.ChunkID, p.DocumentID, p.VectorRank, p.KeywordRank, p.Fused, p.Rerank}
	}
	ms := map[string]float64{}
	for k, d := range r.Stages {
		ms[k] = float64(d.Microseconds()) / 1000
	}
	return map[string]any{"generation": r.Generation.ID, "candidates": rows, "dropped": r.Dropped, "degraded": r.Degraded, "stage_ms": ms}
}
