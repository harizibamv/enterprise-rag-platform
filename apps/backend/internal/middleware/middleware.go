// Package middleware holds the steps that run around every request.
package middleware

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/propagation"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/errs"
	"enterprise-rag-platform/backend/internal/lib/auth"
	"enterprise-rag-platform/backend/internal/lib/ratelimit"
	"enterprise-rag-platform/backend/internal/lib/telemetry"
	"enterprise-rag-platform/backend/internal/model"
	"enterprise-rag-platform/backend/internal/sqlerr"
)

const authTimeout = 5 * time.Second

type Resolver interface {
	Resolve(ctx context.Context, id auth.Identity) (model.User, error)
}

type Middleware struct {
	Log      zerolog.Logger
	Metrics  *telemetry.Metrics
	Verifier auth.Verifier
	Resolver Resolver
	Limiter  *ratelimit.Limiter
	Limits   config.Limits
}

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// RequestID keeps a client's ID only when it is short and safe to log.
func (m *Middleware) RequestID(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		id := c.Request().Header.Get(echo.HeaderXRequestID)
		if !requestIDPattern.MatchString(id) {
			id = uuid.NewString()
		}
		c.Response().Header().Set(echo.HeaderXRequestID, id)
		return next(c)
	}
}

// Observe opens the request's trace, measures it and writes one access log line. It turns
// errors into responses itself, so that the recorded status is the one the client got.
func (m *Middleware) Observe(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		start := time.Now()
		req := c.Request()
		ctx := otel.GetTextMapPropagator().Extract(req.Context(), propagation.HeaderCarrier(req.Header))
		route := c.Path()
		if route == "" {
			route = "unmatched"
		}
		ctx, span := telemetry.Start(ctx, "http "+req.Method+" "+route, attribute.String("http.route", route))
		defer span.End()
		log := m.Log.With().Str("trace_id", telemetry.TraceID(ctx)).Str("request_id", c.Response().Header().Get(echo.HeaderXRequestID)).Logger()
		c.SetRequest(req.WithContext(log.WithContext(ctx)))

		if err := next(c); err != nil {
			c.Error(err)
		}
		status, elapsed := c.Response().Status, time.Since(start)
		span.SetAttributes(attribute.Int("http.response.status_code", status))
		m.Metrics.HTTPDuration.WithLabelValues(route, req.Method, strconv.Itoa(status)).Observe(elapsed.Seconds())
		// Read the logger again: authentication added the tenant and user.
		event := zerolog.Ctx(c.Request().Context()).Info()
		if status >= http.StatusInternalServerError {
			event = zerolog.Ctx(c.Request().Context()).Error()
		}
		event.Str("route", route).Str("method", req.Method).Int("status", status).Dur("duration_ms", elapsed).Msg("request")
		return nil
	}
}

// Shed refuses work beyond a fixed number of requests in progress.
func (m *Middleware) Shed() echo.MiddlewareFunc {
	slots := make(chan struct{}, m.Limits.MaxInFlight)
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
				return next(c)
			default:
				m.Metrics.RateLimited.WithLabelValues("in_flight").Inc()
				return errs.Unavailable(1)
			}
		}
	}
}

// Authenticate verifies the token and loads the user. Tenant and user come from here and nowhere else.
func (m *Middleware) Authenticate(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		scheme, token, _ := strings.Cut(c.Request().Header.Get(echo.HeaderAuthorization), " ")
		if !strings.EqualFold(scheme, "Bearer") || token == "" {
			return errs.Unauthorized()
		}
		base := c.Request().Context()
		ctx, cancel := context.WithTimeout(base, authTimeout)
		defer cancel()
		id, err := m.Verifier.Verify(ctx, token)
		if err != nil {
			return errs.Unauthorized()
		}
		user, err := m.Resolver.Resolve(ctx, id)
		if err != nil {
			return err
		}
		log := zerolog.Ctx(base).With().Str("tenant_id", user.TenantID.String()).Str("user_id", user.ID.String()).Logger()
		c.SetRequest(c.Request().WithContext(log.WithContext(model.WithUser(base, user))))
		return next(c)
	}
}

// RateLimit runs after authentication, because the keys are the tenant and the user.
func (m *Middleware) RateLimit(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		ctx := c.Request().Context()
		user, ok := model.UserFrom(ctx)
		if !ok {
			return errs.Unauthorized()
		}
		d := m.Limiter.Allow(ctx,
			ratelimit.Rule{Scope: "user", Key: user.TenantID.String() + ":" + user.ID.String(), PerMinute: m.Limits.RequestsPerMinute},
			ratelimit.Rule{Scope: "tenant", Key: user.TenantID.String(), PerMinute: m.Limits.TenantPerMinute})
		if d.Fallback {
			m.Metrics.LimiterFallback.Inc()
		}
		if !d.Allowed {
			m.Metrics.RateLimited.WithLabelValues(d.Scope).Inc()
			zerolog.Ctx(ctx).Warn().Str("scope", d.Scope).Msg("rate limited")
			return errs.TooManyRequests(ratelimit.Seconds(d.RetryAfter))
		}
		return next(c)
	}
}

// ErrorHandler writes every error response. Causes go to the log, never to the client.
func ErrorHandler(err error, c echo.Context) {
	if c.Response().Committed {
		return
	}
	var out *errs.HTTPError
	var echoErr *echo.HTTPError
	switch {
	case errors.As(err, &out):
	case errors.As(err, &echoErr):
		out = &errs.HTTPError{Code: strings.ToUpper(strings.ReplaceAll(http.StatusText(echoErr.Code), " ", "_")), Message: http.StatusText(echoErr.Code), Status: echoErr.Code}
	default:
		_ = errors.As(sqlerr.Convert(err), &out)
	}
	if out.Status >= http.StatusInternalServerError {
		zerolog.Ctx(c.Request().Context()).Error().Str("cause", sqlerr.Safe(err)).Str("code", out.Code).Msg("request failed")
	}
	if out.RetryAfter > 0 {
		c.Response().Header().Set(echo.HeaderRetryAfter, strconv.Itoa(out.RetryAfter))
	}
	if c.Request().Method == http.MethodHead {
		_ = c.NoContent(out.Status)
		return
	}
	_ = c.JSON(out.Status, out)
}
