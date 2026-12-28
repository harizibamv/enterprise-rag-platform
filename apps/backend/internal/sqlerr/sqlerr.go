// Package sqlerr converts PostgreSQL errors into safe application errors.
package sqlerr

import (
	"context"
	"errors"
	"net"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"enterprise-rag-platform/backend/internal/errs"
)

const (
	notNull    = "23502"
	foreignKey = "23503"
	unique     = "23505"
	check      = "23514"
)

// Convert never includes table data or server messages in its result.
func Convert(err error) error {
	var httpErr *errs.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return errs.NotFound()
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case unique:
			return errs.Conflict("ALREADY_EXISTS", "The resource already exists")
		case foreignKey:
			return errs.BadRequest("INVALID_REFERENCE", "A referenced resource does not exist")
		case notNull, check:
			return errs.BadRequest("INVALID_VALUE", "A value does not meet the required conditions")
		}
		// Class 08 is a connection failure, 53 is insufficient resources, 57 is operator intervention.
		if strings.HasPrefix(pgErr.Code, "08") || strings.HasPrefix(pgErr.Code, "53") || strings.HasPrefix(pgErr.Code, "57") {
			return errs.Unavailable(2)
		}
		return errs.Internal()
	}
	var connErr *pgconn.ConnectError
	var netErr net.Error
	if errors.As(err, &connErr) || errors.As(err, &netErr) || errors.Is(err, context.DeadlineExceeded) {
		return errs.Unavailable(2)
	}
	return errs.Internal()
}

// Safe describes an error for logs. PostgreSQL messages can quote values, so only the code is kept.
func Safe(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return "postgres " + pgErr.Code + " " + pgErr.ConstraintName
	}
	return err.Error()
}
