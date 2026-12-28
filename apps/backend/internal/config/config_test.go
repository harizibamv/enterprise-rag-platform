package config

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const secret = "0123456789abcdef0123456789abcdef"

func load(vars map[string]string) (*Config, error) {
	return Load(func() []string {
		out := make([]string, 0, len(vars))
		for k, v := range vars {
			out = append(out, k+"="+v)
		}
		return out
	}, func(k string) string { return vars[k] })
}

func TestLoadNestedValues(t *testing.T) {
	cfg, err := load(map[string]string{
		"RAG_AUTH__LOCAL_SECRET": secret, "RAG_DATABASE__MAX_CONNS": "7",
		"RAG_SERVER__WRITE_TIMEOUT": "45s", "RAG_SERVER__CORS_ORIGINS": "http://a,http://b",
	})
	require.NoError(t, err)
	require.EqualValues(t, 7, cfg.Database.MaxConns)
	require.Equal(t, 45*time.Second, cfg.Server.WriteTimeout)
	require.Equal(t, []string{"http://a", "http://b"}, cfg.Server.CORSOrigins)
}

// Boilerplate problem 7: a redis:// URL was passed where host:port is expected.
func TestRedisAddressMustBeHostPort(t *testing.T) {
	_, err := load(map[string]string{"RAG_AUTH__LOCAL_SECRET": secret, "RAG_REDIS__ADDRESS": "redis://localhost:6379"})
	require.ErrorContains(t, err, "Address")
}

func TestLocalIssuerRefusesProduction(t *testing.T) {
	_, err := load(map[string]string{"RAG_AUTH__LOCAL_SECRET": secret, "RAG_ENV": "production"})
	require.ErrorContains(t, err, "must not run in production")
}

func TestAnthropicNeedsKey(t *testing.T) {
	_, err := load(map[string]string{"RAG_AUTH__LOCAL_SECRET": secret, "RAG_LLM__PROVIDER": "anthropic"})
	require.ErrorContains(t, err, "ANTHROPIC_API_KEY")
}
