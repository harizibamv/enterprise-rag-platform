package sqlerr

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"

	"enterprise-rag-platform/backend/internal/errs"
)

func TestConvert(t *testing.T) {
	secret := "contract-with-acme"
	for name, tc := range map[string]struct {
		err    error
		status int
	}{
		"no rows":     {fmt.Errorf("x: %w", pgx.ErrNoRows), 404},
		"unique":      {&pgconn.PgError{Code: "23505", Message: secret, Detail: secret}, 409},
		"foreign key": {&pgconn.PgError{Code: "23503", Message: secret}, 400},
		"shutdown":    {&pgconn.PgError{Code: "57P01"}, 503},
		"unknown pg":  {&pgconn.PgError{Code: "42P01", Message: secret}, 500},
		"timeout":     {context.DeadlineExceeded, 503},
		"other":       {errors.New(secret), 500},
		"http":        {fmt.Errorf("x: %w", errs.Forbidden()), 403},
	} {
		t.Run(name, func(t *testing.T) {
			var he *errs.HTTPError
			require.ErrorAs(t, Convert(tc.err), &he)
			require.Equal(t, tc.status, he.Status)
			require.NotContains(t, he.Message, secret)
		})
	}
	require.NotContains(t, Safe(&pgconn.PgError{Code: "22P02", Message: secret}), secret)
}
