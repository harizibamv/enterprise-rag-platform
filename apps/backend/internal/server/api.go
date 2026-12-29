package server

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/database"
	"enterprise-rag-platform/backend/internal/handler"
	"enterprise-rag-platform/backend/internal/lib/auth"
	"enterprise-rag-platform/backend/internal/lib/blob"
	"enterprise-rag-platform/backend/internal/lib/cache"
	"enterprise-rag-platform/backend/internal/lib/connector"
	"enterprise-rag-platform/backend/internal/lib/embed"
	"enterprise-rag-platform/backend/internal/lib/guard"
	"enterprise-rag-platform/backend/internal/lib/llm"
	"enterprise-rag-platform/backend/internal/lib/parse"
	"enterprise-rag-platform/backend/internal/lib/queue"
	"enterprise-rag-platform/backend/internal/lib/ratelimit"
	"enterprise-rag-platform/backend/internal/lib/rerank"
	"enterprise-rag-platform/backend/internal/lib/telemetry"
	"enterprise-rag-platform/backend/internal/middleware"
	"enterprise-rag-platform/backend/internal/router"
	"enterprise-rag-platform/backend/internal/service"
)

const readyTimeout = 2 * time.Second

// Stores are the connections that every long-running mode shares.
type Stores struct {
	DB    *database.Database
	Redis *redis.Client
	Blobs *blob.Disk
}

// OpenStores needs PostgreSQL. Redis may be down, because every use of it has a fallback.
func OpenStores(ctx context.Context, cfg *config.Config) (*Stores, error) {
	db, err := database.New(ctx, cfg.Database)
	if err != nil {
		return nil, err
	}
	blobs, err := blob.NewDisk(cfg.Blob.Root)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Stores{DB: db, Redis: queue.NewRedis(cfg.Redis), Blobs: blobs}, nil
}

func (s *Stores) Close(context.Context) error {
	s.DB.Close()
	if err := s.Redis.Close(); err != nil {
		return fmt.Errorf("close redis: %w", err)
	}
	return s.Blobs.Close()
}

func (s *Stores) Health() *handler.Health {
	return &handler.Health{Timeout: readyTimeout, Checks: []handler.Check{
		{Name: "postgres", Required: true, Ping: s.DB.Pool.Ping},
		{Name: "redis", Ping: func(ctx context.Context) error { return s.Redis.Ping(ctx).Err() }},
	}}
}

// NewAPI builds the HTTP handler of the serving plane.
func NewAPI(cfg *config.Config, s *Stores, verifier auth.Verifier, provider llm.Provider, m *telemetry.Metrics, log zerolog.Logger) http.Handler {
	questions := service.NewQuestions(s.DB, NewRetriever(cfg, s, m), provider, cfg, m, time.Now)
	questions.Cache = cache.New(s.Redis, time.Now)
	identity := service.NewIdentity(s.DB)
	return router.New(cfg, &middleware.Middleware{
		Log: log, Metrics: m, Verifier: verifier, Resolver: identity,
		Limiter: ratelimit.New(s.Redis, time.Now), Limits: cfg.Limits,
	}, router.Handlers{
		Health:    s.Health(),
		Documents: &handler.Documents{Service: service.NewDocuments(s.DB, s.Blobs)},
		Admin:     &handler.Admin{Identity: identity},
		Questions: &handler.Questions{Service: questions},
	})
}

// NewOps serves metrics and health on an internal port, for the API and for every worker.
func NewOps(s *Stores, m *telemetry.Metrics) http.Handler {
	mux := http.NewServeMux()
	health := router.Ops(s.Health())
	mux.Handle("GET /metrics", promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{}))
	mux.Handle("/", health)
	return mux
}

// NewRetriever builds hybrid search over PostgreSQL.
func NewRetriever(cfg *config.Config, s *Stores, m *telemetry.Metrics) *service.Retriever {
	embedders, _ := embed.FromConfig(cfg.Embedding)
	index := &service.PostgresIndex{DB: s.DB, Config: cfg.Retrieval, Metrics: m, Now: time.Now}
	r := service.NewRetriever(s.DB, index, embedders, rerank.FromConfig(cfg.Rerank), cfg.Retrieval, m, time.Now)
	r.Cache = cache.New(s.Redis, time.Now)
	return r
}

// NewIngest builds the pipeline. Parsing runs in a child process unless configured inline.
func NewIngest(cfg *config.Config, s *Stores, m *telemetry.Metrics, log zerolog.Logger) (*service.Ingest, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	parser := parse.Child(self, cfg.Ingest.ParseTimeout)
	if cfg.Ingest.ParseInline {
		parser = parse.Inline
	}
	embedders, _ := embed.FromConfig(cfg.Embedding)
	in := &service.Ingest{
		DB: s.DB, Blobs: s.Blobs, Parser: parser, Scanner: guard.TestFileScanner{}, Embedders: embedders, Cache: cache.New(s.Redis, time.Now),
		Config: cfg.Ingest, Batch: cfg.Embedding.Batch, Metrics: m, Log: log,
	}
	if cfg.Ingest.CrashAt != "" {
		in.Hook = func(point string) {
			if point == cfg.Ingest.CrashAt {
				os.Exit(137) // The same as a kill: nothing is flushed, released or rolled back.
			}
		}
	}
	return in, nil
}

// NewSync builds the watched-folder connector.
func NewSync(cfg *config.Config, s *Stores, m *telemetry.Metrics, log zerolog.Logger) *service.Sync {
	return &service.Sync{
		DB: s.DB, Documents: service.NewDocuments(s.DB, s.Blobs), Metrics: m, Log: log,
		Connector: &connector.Folder{Root: cfg.Ingest.WatchRoot, MaxSize: cfg.Limits.MaxUploadBytes, Now: time.Now},
	}
}

func Address(port int) string { return net.JoinHostPort("", strconv.Itoa(port)) }
