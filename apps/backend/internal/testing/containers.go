// Package testing starts real PostgreSQL and Redis containers for integration tests.
package testing

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/database"
)

const (
	PostgresImage = "pgvector/pgvector:1.0.0-pg18"
	RedisImage    = "redis:8.6.10-alpine"
	startup       = 2 * time.Minute
	password      = "p@ss:w/rd+%" // Awkward on purpose: DSN escaping must cope with it.
)

// Some Docker Desktop builds are not recognised by Testcontainers, which then mounts the Windows pipe
// into its cleanup container instead of the Linux socket, and that container exits at once.
func init() {
	const key = "TESTCONTAINERS_DOCKER_SOCKET_OVERRIDE"
	if _, set := os.LookupEnv(key); runtime.GOOS == "windows" && !set {
		_ = os.Setenv(key, "/var/run/docker.sock")
	}
}

type server struct {
	host string
	port int
	err  error
}

// One PostgreSQL server per test binary; every test gets its own database in it.
// The testcontainers reaper removes the container when the process ends.
var postgres = sync.OnceValue(func() server {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	c, err := testcontainers.Run(ctx, PostgresImage,
		testcontainers.WithExposedPorts("5432/tcp"),
		testcontainers.WithEnv(map[string]string{"POSTGRES_USER": "rag_owner", "POSTGRES_PASSWORD": password, "POSTGRES_DB": "postgres"}),
		testcontainers.WithCmd("postgres", "-c", "fsync=off", "-c", "max_connections=300"),
		testcontainers.WithWaitStrategy(wait.ForAll(
			// The image starts a temporary server first, so the message appears twice.
			// Each wait has its own limit of 60 s, which a busy machine exceeds, unless it is set here.
			wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(startup),
			wait.ForListeningPort("5432/tcp").WithStartupTimeout(startup),
		).WithDeadline(startup)),
	)
	if err != nil {
		return server{err: err}
	}
	host, err := c.Host(ctx)
	if err != nil {
		return server{err: err}
	}
	port, err := c.MappedPort(ctx, "5432/tcp")
	if err != nil {
		return server{err: err}
	}
	return server{host: host, port: int(port.Num())}
})

// DatabaseConfig creates an empty database and returns settings for it.
func DatabaseConfig(t *testing.T) config.Database {
	t.Helper()
	s := postgres()
	require.NoError(t, s.err)
	cfg := config.Default().Database
	cfg.Host, cfg.Port, cfg.Name = s.host, s.port, "postgres"
	cfg.Password, cfg.OwnerUser, cfg.OwnerPassword = password, "rag_owner", password
	name := "t_" + uuid.New().String()[:8]
	conn, err := database.OwnerConn(t.Context(), cfg)
	require.NoError(t, err)
	_, err = conn.Exec(t.Context(), fmt.Sprintf("CREATE DATABASE %s", name))
	require.NoError(t, err)
	require.NoError(t, conn.Close(t.Context()))
	cfg.Name = name
	return cfg
}

// Roles belong to the whole server, so parallel tests must not alter them at the same time.
var migrating sync.Mutex

// Database returns a migrated database and a connection as its owner.
func Database(t *testing.T) (*database.Database, *pgx.Conn, config.Database) {
	t.Helper()
	cfg := DatabaseConfig(t)
	migrating.Lock()
	_, _, err := database.Migrate(t.Context(), cfg)
	migrating.Unlock()
	require.NoError(t, err)
	conn, err := database.OwnerConn(t.Context(), cfg)
	require.NoError(t, err)
	require.NoError(t, database.EnsureGeneration(t.Context(), conn, "fake-hash", "v1", 384, "structure-v1"))
	require.NoError(t, conn.Close(t.Context()))
	db, err := database.New(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(db.Close)
	owner, err := database.OwnerConn(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = owner.Close(context.Background()) })
	return db, owner, cfg
}

var redisServer = sync.OnceValue(func() server {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	c, err := testcontainers.Run(ctx, RedisImage, testcontainers.WithExposedPorts("6379/tcp"),
		testcontainers.WithWaitStrategy(wait.ForLog("Ready to accept connections").WithStartupTimeout(startup)))
	if err != nil {
		return server{err: err}
	}
	endpoint, err := c.Endpoint(ctx, "")
	return server{host: endpoint, err: err}
})

// RedisAddress returns host:port of a Redis shared by the test binary. Keys must be unique per test.
func RedisAddress(t *testing.T) string {
	t.Helper()
	s := redisServer()
	require.NoError(t, s.err)
	return s.host
}
