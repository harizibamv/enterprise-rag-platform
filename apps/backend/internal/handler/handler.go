// Package handler translates between HTTP and the services.
package handler

import (
	"context"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"enterprise-rag-platform/backend/internal/errs"
	"enterprise-rag-platform/backend/internal/model"
	"enterprise-rag-platform/backend/internal/service"
	"enterprise-rag-platform/backend/internal/validation"
)

// Request is a pointer to a request type that can validate itself.
type Request[T any] interface {
	*T
	validation.Validatable
}

// JSON adapts a typed function to Echo. It allocates a new request value for every call, so
// concurrent requests cannot share or inherit fields.
func JSON[T any, P Request[T], Res any](status int, fn func(context.Context, model.User, P) (Res, error)) echo.HandlerFunc {
	return func(c echo.Context) error {
		user, ok := model.UserFrom(c.Request().Context())
		if !ok {
			return errs.Unauthorized()
		}
		req := P(new(T))
		if err := validation.BindAndValidate(c, req); err != nil {
			return err
		}
		res, err := fn(c.Request().Context(), user, req)
		if err != nil {
			return err
		}
		if status == http.StatusNoContent {
			return c.NoContent(status)
		}
		return c.JSON(status, res)
	}
}

// Check reports the health of one dependency.
type Check struct {
	Name     string
	Required bool
	Ping     func(context.Context) error
}

type Health struct {
	Checks  []Check
	Timeout time.Duration
}

// Live says only that the process runs, so a slow database never causes a restart.
func (h *Health) Live(c echo.Context) error {
	return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
}

// Ready fails when a required dependency fails. It never shows error details.
func (h *Health) Ready(c echo.Context) error {
	ctx, cancel := context.WithTimeout(c.Request().Context(), h.Timeout)
	defer cancel()
	status, code, checks := "ok", http.StatusOK, map[string]string{}
	for _, check := range h.Checks {
		checks[check.Name] = "ok"
		if check.Ping(ctx) == nil {
			continue
		}
		checks[check.Name] = "failing"
		if check.Required {
			status, code = "unavailable", http.StatusServiceUnavailable
		} else if status == "ok" {
			status = "degraded"
		}
	}
	return c.JSON(code, map[string]any{"status": status, "checks": checks})
}

type Documents struct {
	Service *service.Documents
}

type idRequest struct {
	ID string `param:"id" json:"-" validate:"required,uuid"`
}

func (r *idRequest) Validate() error { return validation.Struct(r) }

type listRequest struct {
	Cursor string `query:"cursor" json:"-" validate:"omitempty,uuid"`
	Limit  int    `query:"limit" json:"-" validate:"min=0,max=100"`
}

func (r *listRequest) Validate() error { return validation.Struct(r) }

func (r *listRequest) page() (before uuid.UUID, limit int) {
	before, limit = uuid.Max, 50
	if r.Cursor != "" {
		before = uuid.MustParse(r.Cursor)
	}
	if r.Limit > 0 {
		limit = r.Limit
	}
	return before, limit
}

type aclRequest struct {
	ID string `param:"id" json:"-" validate:"required,uuid"`
	model.ACL
}

func (r *aclRequest) Validate() error { return validation.Struct(r) }

type fileRequest struct {
	ID      string `param:"id" json:"-" validate:"required,uuid"`
	Version int    `param:"version" json:"-" validate:"min=1"`
}

func (r *fileRequest) Validate() error { return validation.Struct(r) }

type uploadRequest struct {
	Key            string   `json:"-" validate:"required,max=200,printascii"`
	Title          string   `form:"title" json:"-" validate:"required,max=300"`
	Principals     []string `form:"principals" json:"-" validate:"required,min=1,max=500"`
	Classification *int16   `form:"classification" json:"-" validate:"required,min=0,max=3"`
}

func (r *uploadRequest) Validate() error { return validation.Struct(r) }

func caller(c echo.Context) model.User {
	u, _ := model.UserFrom(c.Request().Context())
	return u
}

// withFile opens the uploaded part, whose size the body limit has already bounded.
func withFile(c echo.Context, fn func(name string, f io.ReadSeeker) error) error {
	header, err := c.FormFile("file")
	if err != nil {
		return errs.BadRequest("FILE_REQUIRED", "A multipart field named file is required")
	}
	f, err := header.Open()
	if err != nil {
		return err
	}
	defer func() { _ = f.Close(); _ = c.Request().MultipartForm.RemoveAll() }()
	return fn(header.Filename, f)
}

func (h *Documents) Create(c echo.Context) error {
	req := &uploadRequest{Key: c.Request().Header.Get("Idempotency-Key")}
	if err := validation.BindAndValidate(c, req); err != nil {
		return err
	}
	return withFile(c, func(name string, f io.ReadSeeker) error {
		res, err := h.Service.Create(c.Request().Context(), caller(c), req.Key, service.Upload{
			Title: req.Title, Filename: name, Content: f, ACL: model.ACL{Principals: req.Principals, Classification: *req.Classification},
		})
		if err != nil {
			return err
		}
		return c.JSON(http.StatusAccepted, res)
	})
}

func (h *Documents) Replace(c echo.Context) error {
	req := new(idRequest)
	if err := validation.BindAndValidate(c, req); err != nil {
		return err
	}
	return withFile(c, func(name string, f io.ReadSeeker) error {
		res, err := h.Service.Replace(c.Request().Context(), caller(c), uuid.MustParse(req.ID), name, f)
		if err != nil {
			return err
		}
		return c.JSON(http.StatusAccepted, res)
	})
}

func (h *Documents) List(ctx context.Context, u model.User, req *listRequest) (model.Page[model.Document], error) {
	before, limit := req.page()
	return h.Service.List(ctx, u, before, limit)
}

func (h *Documents) Get(ctx context.Context, u model.User, req *idRequest) (model.Document, error) {
	return h.Service.Get(ctx, u, uuid.MustParse(req.ID))
}

func (h *Documents) SetACL(ctx context.Context, u model.User, req *aclRequest) (any, error) {
	return nil, h.Service.SetACL(ctx, u, uuid.MustParse(req.ID), req.ACL)
}

func (h *Documents) Delete(ctx context.Context, u model.User, req *idRequest) (any, error) {
	return nil, h.Service.Delete(ctx, u, uuid.MustParse(req.ID))
}

func (h *Documents) Failures(ctx context.Context, u model.User, req *listRequest) (model.Page[model.Document], error) {
	before, limit := req.page()
	return h.Service.Failures(ctx, u, before, limit)
}

func (h *Documents) Retry(ctx context.Context, u model.User, req *idRequest) (any, error) {
	return nil, h.Service.Retry(ctx, u, uuid.MustParse(req.ID))
}

// File always downloads. An uploaded HTML file must not run on this origin.
func (h *Documents) File(c echo.Context) error {
	req := new(fileRequest)
	if err := validation.BindAndValidate(c, req); err != nil {
		return err
	}
	r, name, err := h.Service.Open(c.Request().Context(), caller(c), uuid.MustParse(req.ID), req.Version)
	if err != nil {
		return err
	}
	defer func() { _ = r.Close() }()
	c.Response().Header().Set(echo.HeaderContentDisposition, contentDisposition(name))
	return c.Stream(http.StatusOK, echo.MIMEOctetStream, r)
}

type Admin struct {
	Identity *service.Identity
}

type memberRequest struct {
	Group string `param:"id" json:"-" validate:"required,max=63"`
	User  string `param:"user" json:"-" validate:"required,uuid"`
}

func (r *memberRequest) Validate() error {
	if err := validation.Struct(r); err != nil {
		return err
	}
	acl := model.ACL{Principals: []string{"grp:" + r.Group}}
	if !acl.Normalise() {
		return errs.BadRequest("INVALID_GROUP", "Group IDs use lower-case letters, digits, - and _")
	}
	return nil
}

func (h *Admin) SetMember(present bool) func(context.Context, model.User, *memberRequest) (any, error) {
	return func(ctx context.Context, u model.User, req *memberRequest) (any, error) {
		return nil, h.Identity.SetMember(ctx, u, req.Group, uuid.MustParse(req.User), present)
	}
}

func contentDisposition(name string) string {
	return mime.FormatMediaType("attachment", map[string]string{"filename": name})
}
