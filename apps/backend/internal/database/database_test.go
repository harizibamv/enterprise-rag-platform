package database

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"enterprise-rag-platform/backend/internal/config"
)

// Boilerplate problem: pool limits were configured but never applied.
func TestPoolConfigAppliesLimits(t *testing.T) {
	cfg := config.Default().Database
	cfg.MaxConns, cfg.MinConns, cfg.MaxConnLifetime, cfg.MaxConnIdleTime = 7, 3, 11*time.Minute, 13*time.Second
	pc, err := PoolConfig(cfg)
	require.NoError(t, err)
	require.EqualValues(t, 7, pc.MaxConns)
	require.EqualValues(t, 3, pc.MinConns)
	require.Equal(t, 11*time.Minute, pc.MaxConnLifetime)
	require.Equal(t, 13*time.Second, pc.MaxConnIdleTime)
}

// Boilerplate problem: url.QueryEscape turned a space into "+", and the user name was not escaped.
func TestDSNEscapesCredentials(t *testing.T) {
	cfg := config.Default().Database
	pc, err := pgx.ParseConfig(DSN(cfg, "us er@x", "p +/@:%?#"))
	require.NoError(t, err)
	require.Equal(t, "us er@x", pc.User)
	require.Equal(t, "p +/@:%?#", pc.Password)
}
