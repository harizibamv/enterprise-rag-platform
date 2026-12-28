package validation

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"enterprise-rag-platform/backend/internal/errs"
)

type body struct {
	Name string `json:"name" validate:"required,max=5"`
	Age  int    `json:"age"`
	err  error
}

func (b *body) Validate() error {
	if b.err != nil {
		return b.err
	}
	return Struct(b)
}

// Boilerplate problem 10: splitting the bind error text could panic, and so could an unknown validation error.
func TestBindAndValidateNeverPanics(t *testing.T) {
	cases := map[string]struct {
		body, contentType string
		custom            error
		status            int
		field             string
	}{
		"broken json":     {body: `{"name":`, contentType: "application/json", status: 400},
		"wrong type":      {body: `{"name":"a","age":"x"}`, contentType: "application/json", status: 400, field: "age"},
		"wrong media":     {body: `name`, contentType: "text/csv", status: 415},
		"missing":         {body: `{}`, contentType: "application/json", status: 400, field: "name"},
		"arbitrary error": {body: `{"name":"a"}`, contentType: "application/json", custom: errors.New("boom"), status: 400},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", tc.contentType)
			c := echo.New().NewContext(req, httptest.NewRecorder())
			err := BindAndValidate(c, &body{err: tc.custom})
			var he *errs.HTTPError
			require.ErrorAs(t, err, &he)
			require.Equal(t, tc.status, he.Status)
			if tc.field != "" {
				require.Equal(t, tc.field, he.Errors[0].Field)
			}
		})
	}
}
