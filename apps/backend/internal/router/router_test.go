package router

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/handler"
	"enterprise-rag-platform/backend/internal/lib/telemetry"
	"enterprise-rag-platform/backend/internal/middleware"
)

func TestOpenAPIMatchesTheRoutes(t *testing.T) {
	cfg := config.Default()
	e := New(&cfg, &middleware.Middleware{Metrics: telemetry.NewMetrics(), Limits: cfg.Limits}, Handlers{Health: &handler.Health{}, Documents: &handler.Documents{}, Admin: &handler.Admin{}, Questions: &handler.Questions{}})
	param := regexp.MustCompile(`:(\w+)`)
	var routes, described []string
	for _, r := range e.Routes() {
		if r.Method == "echo_route_not_found" {
			continue
		}
		routes = append(routes, r.Method+" "+param.ReplaceAllString(r.Path, "{$1}"))
	}
	ops, err := handler.Operations()
	require.NoError(t, err)
	for _, o := range ops {
		described = append(described, o.Method+" "+o.Path)
		require.NotEmpty(t, o.Summary)
		require.NotEmpty(t, o.Responses)
	}
	require.ElementsMatch(t, routes, described)

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/docs", nil))
	require.Equal(t, 200, rec.Code)
	require.Contains(t, rec.Body.String(), "/api/v1/questions")
	require.NotContains(t, rec.Body.String(), "<script")
}
