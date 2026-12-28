// Package validation binds and validates requests using typed errors only.
package validation

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	"github.com/go-playground/validator/v10"
	"github.com/labstack/echo/v4"

	"enterprise-rag-platform/backend/internal/errs"
)

// Validatable requests check themselves. Most call Struct.
type Validatable interface{ Validate() error }

var validate = newValidator()

func newValidator() *validator.Validate {
	v := validator.New(validator.WithRequiredStructEnabled())
	v.RegisterTagNameFunc(func(f reflect.StructField) string {
		for _, tag := range []string{"json", "param", "query", "form"} {
			if name, _, _ := strings.Cut(f.Tag.Get(tag), ","); name != "" && name != "-" {
				return name
			}
		}
		return f.Name
	})
	return v
}

func Struct(v any) error { return validate.Struct(v) }

func BindAndValidate(c echo.Context, payload Validatable) error {
	if err := c.Bind(payload); err != nil {
		return bindError(err)
	}
	if err := payload.Validate(); err != nil {
		return validationError(err)
	}
	return nil
}

func bindError(err error) error {
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		return errs.BadRequest("INVALID_BODY", "The request body has a value of the wrong type",
			errs.FieldError{Field: typeErr.Field, Error: "must be of type " + typeErr.Type.String()})
	}
	var echoErr *echo.HTTPError
	if errors.As(err, &echoErr) && echoErr.Code != http.StatusBadRequest {
		return &errs.HTTPError{Code: "INVALID_REQUEST", Message: http.StatusText(echoErr.Code), Status: echoErr.Code}
	}
	return errs.BadRequest("INVALID_BODY", "The request could not be read")
}

func validationError(err error) error {
	var httpErr *errs.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr
	}
	var fields validator.ValidationErrors
	if !errors.As(err, &fields) {
		return errs.BadRequest("VALIDATION_FAILED", "Validation failed")
	}
	out := make([]errs.FieldError, 0, len(fields))
	for _, f := range fields {
		out = append(out, errs.FieldError{Field: f.Field(), Error: describe(f)})
	}
	return errs.BadRequest("VALIDATION_FAILED", "Validation failed", out...)
}

func describe(f validator.FieldError) string {
	switch f.Tag() {
	case "required":
		return "is required"
	case "min":
		return "must be at least " + f.Param()
	case "max":
		return "must not exceed " + f.Param()
	case "oneof":
		return "must be one of: " + f.Param()
	case "uuid":
		return "must be a valid UUID"
	default:
		return fmt.Sprintf("failed the %q check", f.Tag())
	}
}
