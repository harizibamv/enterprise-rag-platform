//go:build integration

package database_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"enterprise-rag-platform/backend/internal/database"
	ragtest "enterprise-rag-platform/backend/internal/testing"
)

func addTenant(t *testing.T, owner *pgx.Conn) uuid.UUID {
	t.Helper()
	id := uuid.New()
	_, err := owner.Exec(t.Context(), "INSERT INTO tenants (id, external_id, name) VALUES ($1, $2, 'T')", id, id.String())
	require.NoError(t, err)
	return id
}

func TestMigrateTwiceIsANoOp(t *testing.T) {
	cfg := ragtest.DatabaseConfig(t)
	from, to, err := database.Migrate(t.Context(), cfg)
	require.NoError(t, err)
	require.Zero(t, from)
	require.Positive(t, to)
	from, again, err := database.Migrate(t.Context(), cfg)
	require.NoError(t, err)
	require.Equal(t, to, from)
	require.Equal(t, to, again)
}

func TestR1_RowLevelSecurityIsolatesTenants(t *testing.T) {
	db, owner, _ := ragtest.Database(t)
	a, b := addTenant(t, owner), addTenant(t, owner)
	ctx := t.Context()
	insert := func(as, row uuid.UUID) error {
		return db.InTenant(ctx, as, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, "INSERT INTO groups (tenant_id, id) VALUES ($1, 'ops')", row)
			return err
		})
	}
	require.NoError(t, insert(a, a))
	require.Error(t, insert(b, a), "a tenant cannot write another tenant's row")

	count := func(tx pgx.Tx) (n int, err error) {
		err = tx.QueryRow(ctx, "SELECT count(*) FROM groups").Scan(&n)
		return n, err
	}
	for tenant, want := range map[uuid.UUID]int{a: 1, b: 0} {
		require.NoError(t, db.InTenant(ctx, tenant, func(tx pgx.Tx) error {
			n, err := count(tx)
			require.Equal(t, want, n)
			return err
		}))
	}
	// The setting must not survive on a pooled connection.
	for range 30 {
		require.NoError(t, db.InSystem(ctx, func(tx pgx.Tx) error {
			n, err := count(tx)
			require.Zero(t, n)
			return err
		}))
	}
	require.ErrorIs(t, db.InTenant(ctx, uuid.Nil, func(pgx.Tx) error { return nil }), database.ErrNoTenant)
}

func TestR1_EveryTenantTableHasRowLevelSecurity(t *testing.T) {
	_, owner, _ := ragtest.Database(t)
	rows, err := owner.Query(t.Context(), `SELECT c.relname FROM pg_class c JOIN pg_attribute a ON a.attrelid = c.oid
		WHERE a.attname = 'tenant_id' AND c.relkind IN ('r', 'p') AND NOT c.relispartition AND NOT c.relrowsecurity`)
	require.NoError(t, err)
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Equal(t, []string{"outbox"}, names, "only the outbox, which holds IDs, is read across tenants")

	// Partitions carry no policy of their own, so the application must have no direct access to them.
	rows, err = owner.Query(t.Context(), `SELECT relname FROM pg_class WHERE relispartition AND relkind = 'r'
		AND has_table_privilege('rag_app', oid, 'SELECT,INSERT,UPDATE,DELETE')`)
	require.NoError(t, err)
	names, err = pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	require.Empty(t, names)
}

func TestR1_KeywordFunctionNeedsATenant(t *testing.T) {
	db, _, _ := ragtest.Database(t)
	err := db.InSystem(t.Context(), func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), "SELECT * FROM search_keyword(1, 'x'::tsquery, '{1}', 3::smallint, 10)")
		return err
	})
	require.ErrorContains(t, err, "tenant is not set")
}

func TestSharedSnapshotSeesOneState(t *testing.T) {
	db, owner, _ := ragtest.Database(t)
	tenant := addTenant(t, owner)
	written := make(chan struct{})
	var first, second int
	read := func(ctx context.Context, tx pgx.Tx, n *int) error {
		return tx.QueryRow(ctx, "SELECT count(*) FROM groups").Scan(n)
	}
	e1, e2 := db.InSharedSnapshot(t.Context(), tenant,
		func(ctx context.Context, tx pgx.Tx) error {
			defer close(written)
			if _, err := owner.Exec(ctx, "INSERT INTO groups VALUES ($1, 'late')", tenant); err != nil {
				return err
			}
			return read(ctx, tx, &first)
		},
		func(ctx context.Context, tx pgx.Tx) error { <-written; return read(ctx, tx, &second) })
	require.NoError(t, e1)
	require.NoError(t, e2)
	require.Zero(t, first)
	require.Zero(t, second, "a commit between the two reads is invisible to both")
}
