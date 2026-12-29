// Package config loads and validates service configuration from RAG_ environment variables.
// Nested keys use a double underscore: RAG_DATABASE__HOST.
package config

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-playground/validator/v10"
	"github.com/knadh/koanf/providers/env/v2"
	"github.com/knadh/koanf/v2"
)

// Prefix is the environment variable prefix for every setting.
const Prefix = "RAG_"

type Config struct {
	Env       string    `koanf:"env" validate:"required,oneof=local test staging production"`
	Server    Server    `koanf:"server"`
	Database  Database  `koanf:"database"`
	Redis     Redis     `koanf:"redis"`
	Auth      Auth      `koanf:"auth"`
	Telemetry Telemetry `koanf:"telemetry"`
	Limits    Limits    `koanf:"limits"`
	Blob      Blob      `koanf:"blob"`
	Ingest    Ingest    `koanf:"ingest"`
	Retrieval Retrieval `koanf:"retrieval"`
	Embedding Embedding `koanf:"embedding"`
	Rerank    Rerank    `koanf:"rerank"`
	LLM       LLM       `koanf:"llm"`
}

type Server struct {
	Port            int           `koanf:"port" validate:"min=1,max=65535"`
	MetricsPort     int           `koanf:"metrics_port" validate:"min=1,max=65535"`
	ReadTimeout     time.Duration `koanf:"read_timeout" validate:"min=1s"`
	WriteTimeout    time.Duration `koanf:"write_timeout" validate:"min=1s"`
	IdleTimeout     time.Duration `koanf:"idle_timeout" validate:"min=1s"`
	ShutdownTimeout time.Duration `koanf:"shutdown_timeout" validate:"min=1s"`
	CORSOrigins     []string      `koanf:"cors_origins"`
}

type Database struct {
	Host     string `koanf:"host" validate:"required"`
	Port     int    `koanf:"port" validate:"min=1,max=65535"`
	Name     string `koanf:"name" validate:"required"`
	SSLMode  string `koanf:"ssl_mode" validate:"required"`
	User     string `koanf:"user" validate:"required"`
	Password string `koanf:"password"`
	// Owner credentials are used only by "rag migrate" and "rag index".
	OwnerUser     string `koanf:"owner_user"`
	OwnerPassword string `koanf:"owner_password"`

	MaxConns        int32         `koanf:"max_conns" validate:"min=2,max=500"`
	MinConns        int32         `koanf:"min_conns" validate:"min=0,ltefield=MaxConns"`
	MaxConnLifetime time.Duration `koanf:"max_conn_lifetime" validate:"min=1s"`
	MaxConnIdleTime time.Duration `koanf:"max_conn_idle_time" validate:"min=1s"`
	StatementLimit  time.Duration `koanf:"statement_limit" validate:"min=100ms"`
}

type Redis struct {
	// Address is host:port, not a URL.
	Address  string `koanf:"address" validate:"required,hostname_port"`
	Password string `koanf:"password"`
	DB       int    `koanf:"db" validate:"min=0,max=15"`
}

type Auth struct {
	Provider       string        `koanf:"provider" validate:"oneof=local clerk"`
	LocalSecret    string        `koanf:"local_secret"`
	LocalTokenTTL  time.Duration `koanf:"local_token_ttl"`
	ClerkSecretKey string        `koanf:"clerk_secret_key"`
}

type Telemetry struct {
	ServiceName  string  `koanf:"service_name" validate:"required"`
	LogLevel     string  `koanf:"log_level" validate:"oneof=debug info warn error"`
	LogFormat    string  `koanf:"log_format" validate:"oneof=json console"`
	OTLPEndpoint string  `koanf:"otlp_endpoint"`
	SampleRatio  float64 `koanf:"sample_ratio" validate:"min=0,max=1"`
}

type Limits struct {
	RequestsPerMinute int   `koanf:"requests_per_minute" validate:"min=1"`
	TenantPerMinute   int   `koanf:"tenant_per_minute" validate:"min=1"`
	MaxInFlight       int   `koanf:"max_in_flight" validate:"min=1"`
	MaxUploadBytes    int64 `koanf:"max_upload_bytes" validate:"min=1024"`
	MaxQuestionRunes  int   `koanf:"max_question_runes" validate:"min=16"`
}

type Blob struct {
	Root string `koanf:"root" validate:"required"`
}

type Ingest struct {
	Concurrency   int           `koanf:"concurrency" validate:"min=1,max=256"`
	MaxAttempts   int           `koanf:"max_attempts" validate:"min=1,max=50"`
	RetryBase     time.Duration `koanf:"retry_base" validate:"min=1ms"`
	ParseTimeout  time.Duration `koanf:"parse_timeout" validate:"min=1s"`
	ParseInline   bool          `koanf:"parse_inline"`
	SweepAfter    time.Duration `koanf:"sweep_after" validate:"min=1s"`
	SyncInterval  time.Duration `koanf:"sync_interval" validate:"min=1s"`
	ReconcileEach time.Duration `koanf:"reconcile_each" validate:"min=1s"`
	WatchRoot     string        `koanf:"watch_root"`
	// CrashAt makes a worker exit at a named point. It works only with RAG_ENV=test.
	CrashAt string `koanf:"crash_at"`
}

type Retrieval struct {
	TopK           int `koanf:"top_k" validate:"min=1,max=200"`
	FusedN         int `koanf:"fused_n" validate:"min=1,max=200"`
	ContextN       int `koanf:"context_n" validate:"min=1,max=50"`
	ContextTokens  int `koanf:"context_tokens" validate:"min=100"`
	ExactThreshold int `koanf:"exact_threshold" validate:"min=0"`
	EFSearch       int `koanf:"ef_search" validate:"min=10,max=1000"`
	// KeywordRows limits how many chunks keyword search ranks for one question.
	KeywordRows int `koanf:"keyword_rows" validate:"min=100"`
	// Below Low there is no answer. Below High the user is asked for detail. The two pairs belong
	// to the cross-encoder and to word coverage, and were fitted on the evaluation questions.
	CrossLow       float64       `koanf:"cross_low" validate:"min=0,max=1"`
	CrossHigh      float64       `koanf:"cross_high" validate:"min=0,max=1,gtefield=CrossLow"`
	CoverageLow    float64       `koanf:"coverage_low" validate:"min=0,max=1"`
	CoverageHigh   float64       `koanf:"coverage_high" validate:"min=0,max=1,gtefield=CoverageLow"`
	Timeout        time.Duration `koanf:"timeout" validate:"min=10ms"`
	AnswerCacheTTL time.Duration `koanf:"answer_cache_ttl"`
}

type Embedding struct {
	Provider string `koanf:"provider" validate:"oneof=fake tei"`
	URL      string `koanf:"url"`
	// Revision is the model commit that the local server must run.
	Revision string        `koanf:"revision"`
	Strategy string        `koanf:"strategy" validate:"oneof=structure-v1 fixed-v1"`
	Batch    int           `koanf:"batch" validate:"min=1,max=256"`
	Timeout  time.Duration `koanf:"timeout" validate:"min=10ms"`
}

type Rerank struct {
	Provider string        `koanf:"provider" validate:"oneof=fake tei none"`
	URL      string        `koanf:"url"`
	Timeout  time.Duration `koanf:"timeout" validate:"min=10ms"`
}

type LLM struct {
	Provider         string        `koanf:"provider" validate:"oneof=fake anthropic"`
	Model            string        `koanf:"model" validate:"required"`
	Effort           string        `koanf:"effort" validate:"oneof=low medium high xhigh max"`
	MaxOutputTokens  int           `koanf:"max_output_tokens" validate:"min=256"`
	Timeout          time.Duration `koanf:"timeout" validate:"min=1s"`
	FirstTokenLimit  time.Duration `koanf:"first_token_limit" validate:"min=10ms"`
	RunTokenCap      int64         `koanf:"run_token_cap" validate:"min=1"`
	RunCostCapPaise  int64         `koanf:"run_cost_cap_paise" validate:"min=1"`
	InputPaisePerM   int64         `koanf:"input_paise_per_m" validate:"min=0"`
	OutputPaisePerM  int64         `koanf:"output_paise_per_m" validate:"min=0"`
	ExternalMaxClass int           `koanf:"external_max_class" validate:"min=0,max=3"`
	FakeFirstToken   time.Duration `koanf:"fake_first_token"`
	FakePerToken     time.Duration `koanf:"fake_per_token"`
	AnthropicAPIKey  string        `koanf:"-"`
}

// Default returns settings that are safe for local development with fake providers.
func Default() Config {
	return Config{
		Env: "local",
		Server: Server{
			Port: 18600, MetricsPort: 18601, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second,
			IdleTimeout: 60 * time.Second, ShutdownTimeout: 30 * time.Second,
		},
		Database: Database{
			Host: "localhost", Port: 18610, Name: "rag", SSLMode: "disable", User: "rag_app",
			MaxConns: 20, MinConns: 2, MaxConnLifetime: time.Hour, MaxConnIdleTime: 5 * time.Minute, StatementLimit: 30 * time.Second,
		},
		Redis:     Redis{Address: "localhost:18611"},
		Auth:      Auth{Provider: "local", LocalTokenTTL: time.Hour},
		Telemetry: Telemetry{ServiceName: "enterprise-rag-platform", LogLevel: "info", LogFormat: "json", SampleRatio: 1},
		Limits:    Limits{RequestsPerMinute: 120, TenantPerMinute: 12000, MaxInFlight: 512, MaxUploadBytes: 20 << 20, MaxQuestionRunes: 2000},
		Blob:      Blob{Root: "./data/blobs"},
		Ingest: Ingest{
			Concurrency: 8, MaxAttempts: 5, RetryBase: 2 * time.Second, ParseTimeout: 30 * time.Second,
			SweepAfter: 5 * time.Minute, SyncInterval: 15 * time.Second, ReconcileEach: 5 * time.Minute,
		},
		Retrieval: Retrieval{
			TopK: 50, FusedN: 40, ContextN: 8, ContextTokens: 3500, ExactThreshold: 20000, EFSearch: 100, KeywordRows: 10_000,
			CrossLow: 0.02, CrossHigh: 0.2, CoverageLow: 0.3, CoverageHigh: 0.45,
			Timeout: 2 * time.Second, AnswerCacheTTL: time.Minute,
		},
		Embedding: Embedding{Provider: "fake", Strategy: "structure-v1", Batch: 32, Timeout: 10 * time.Second},
		Rerank:    Rerank{Provider: "fake", Timeout: 2 * time.Second},
		LLM: LLM{
			Provider: "fake", Model: "claude-opus-5-6", Effort: "low", MaxOutputTokens: 4096,
			Timeout: 2 * time.Minute, FirstTokenLimit: 30 * time.Second, RunTokenCap: 200_000, RunCostCapPaise: 50_000,
			InputPaisePerM: 36_000, OutputPaisePerM: 180_000, ExternalMaxClass: 1,
			FakeFirstToken: 20 * time.Millisecond, FakePerToken: time.Millisecond,
		},
	}
}

// Load reads the environment over the defaults and validates the result.
func Load(environ func() []string, getenv func(string) string) (*Config, error) {
	k := koanf.New(".")
	provider := env.Provider(".", env.Opt{
		Prefix:      Prefix,
		EnvironFunc: environ,
		TransformFunc: func(key, value string) (string, any) {
			key = strings.ReplaceAll(strings.ToLower(strings.TrimPrefix(key, Prefix)), "__", ".")
			if key == "server.cors_origins" {
				return key, strings.Split(value, ",")
			}
			return key, value
		},
	})
	if err := k.Load(provider, nil); err != nil {
		return nil, fmt.Errorf("read environment: %w", err)
	}
	cfg := Default()
	if err := k.Unmarshal("", &cfg); err != nil {
		return nil, fmt.Errorf("decode environment: %w", err)
	}
	cfg.LLM.AnthropicAPIKey = getenv("ANTHROPIC_API_KEY")
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Validate checks single fields and the combinations that would be unsafe.
func (c *Config) Validate() error {
	if err := validator.New().Struct(c); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}
	if c.Ingest.CrashAt != "" && c.Env != "test" {
		return errors.New("RAG_INGEST__CRASH_AT is only for tests")
	}
	switch c.Auth.Provider {
	case "local":
		if c.Env == "production" {
			return errors.New("the local token issuer must not run in production")
		}
		if len(c.Auth.LocalSecret) < 32 {
			return errors.New("RAG_AUTH__LOCAL_SECRET must have at least 32 characters")
		}
	case "clerk":
		if c.Auth.ClerkSecretKey == "" {
			return errors.New("RAG_AUTH__CLERK_SECRET_KEY is required with the clerk provider")
		}
	}
	if c.LLM.Provider == "anthropic" && c.LLM.AnthropicAPIKey == "" {
		return errors.New("ANTHROPIC_API_KEY is required with the anthropic provider")
	}
	if c.Embedding.Provider == "tei" && (c.Embedding.URL == "" || c.Embedding.Revision == "") {
		return errors.New("RAG_EMBEDDING__URL and RAG_EMBEDDING__REVISION are required with the tei provider")
	}
	if c.Rerank.Provider == "tei" && c.Rerank.URL == "" {
		return errors.New("RAG_RERANK__URL is required with the tei provider")
	}
	return nil
}
