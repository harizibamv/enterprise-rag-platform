package handler

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"enterprise-rag-platform/backend/internal/model"
)

type echoRequest struct {
	Name string `json:"name"`
	Note string `json:"note"`
}

func (*echoRequest) Validate() error { return nil }

// Boilerplate problem 1: one request value was shared by all requests. They raced, and an
// omitted field kept the previous caller's value. Run with -race.
func TestParallelRequestsDoNotShareState(t *testing.T) {
	h := JSON(http.StatusOK, func(_ context.Context, _ model.User, r *echoRequest) (echoRequest, error) { return *r, nil })
	e := echo.New()
	var wg sync.WaitGroup
	for i := range 200 {
		wg.Go(func() {
			body, want := fmt.Sprintf(`{"name":"n%d","note":"secret%d"}`, i, i), fmt.Sprintf(`{"name":"n%d","note":"secret%d"}`, i, i)
			if i%2 == 1 {
				body, want = fmt.Sprintf(`{"name":"n%d"}`, i), fmt.Sprintf(`{"name":"n%d","note":""}`, i)
			}
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			c := e.NewContext(req.WithContext(model.WithUser(req.Context(), model.User{ID: uuid.New()})), rec)
			if err := h(c); err != nil {
				t.Error(err)
			}
			if got := strings.TrimSpace(rec.Body.String()); got != want {
				t.Errorf("got %s, want %s", got, want)
			}
		})
	}
	wg.Wait()
}

// Boilerplate problem 9: one endpoint mixed liveness and readiness, and showed raw errors.
func TestHealthSeparatesLivenessAndReadiness(t *testing.T) {
	down := func(context.Context) error { return errors.New("password authentication failed for rag_app") }
	up := func(context.Context) error { return nil }
	get := func(h echo.HandlerFunc) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		require.NoError(t, h(echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)))
		return rec
	}
	h := &Health{Timeout: time.Second, Checks: []Check{{Name: "postgres", Required: true, Ping: down}, {Name: "redis", Ping: up}}}
	require.Equal(t, 200, get(h.Live).Code)
	rec := get(h.Ready)
	require.Equal(t, 503, rec.Code)
	require.NotContains(t, rec.Body.String(), "password")

	h.Checks = []Check{{Name: "postgres", Required: true, Ping: up}, {Name: "redis", Ping: down}}
	rec = get(h.Ready)
	require.Equal(t, 200, rec.Code)
	require.Contains(t, rec.Body.String(), "degraded")
}
