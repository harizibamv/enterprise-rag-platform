// Package router connects routes, middleware and handlers.
package router

import (
	"net/http"
	"strconv"

	"github.com/labstack/echo/v4"
	echomw "github.com/labstack/echo/v4/middleware"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/handler"
	"enterprise-rag-platform/backend/internal/middleware"
)

const jsonBodyLimit = "1M"

type Handlers struct {
	Health    *handler.Health
	Documents *handler.Documents
	Admin     *handler.Admin
	Questions *handler.Questions
}

func New(cfg *config.Config, mw *middleware.Middleware, h Handlers) *echo.Echo {
	e := echo.New()
	e.HideBanner, e.HidePort = true, true
	e.HTTPErrorHandler = middleware.ErrorHandler
	// Never trust forwarding headers until a known proxy is configured.
	e.IPExtractor = echo.ExtractIPDirect()

	e.Use(mw.RequestID, mw.Observe, echomw.RecoverWithConfig(echomw.RecoverConfig{DisableStackAll: true, DisablePrintStack: true}), echomw.Secure())
	if len(cfg.Server.CORSOrigins) > 0 {
		e.Use(echomw.CORSWithConfig(echomw.CORSConfig{AllowOrigins: cfg.Server.CORSOrigins}))
	}
	e.GET("/livez", h.Health.Live)
	e.GET("/readyz", h.Health.Ready)
	e.GET("/docs", handler.Docs)
	e.GET("/openapi.yaml", handler.OpenAPI)

	api := e.Group("/api/v1", mw.Shed(), mw.Authenticate, mw.RateLimit)
	small := echomw.BodyLimit(jsonBodyLimit)
	// One extra megabyte covers the multipart envelope and the other fields.
	large := echomw.BodyLimit(strconv.FormatInt(cfg.Limits.MaxUploadBytes+1<<20, 10))

	api.POST("/questions", h.Questions.Ask, small)
	api.GET("/conversations", handler.JSON(http.StatusOK, h.Questions.Conversations))
	api.GET("/conversations/:id", handler.JSON(http.StatusOK, h.Questions.Messages))
	api.POST("/messages/:id/feedback", handler.JSON(http.StatusNoContent, h.Questions.Feedback), small)

	api.POST("/documents", h.Documents.Create, large)
	api.GET("/documents", handler.JSON(http.StatusOK, h.Documents.List))
	api.GET("/documents/:id", handler.JSON(http.StatusOK, h.Documents.Get))
	api.DELETE("/documents/:id", handler.JSON(http.StatusNoContent, h.Documents.Delete), small)
	api.PUT("/documents/:id/content", h.Documents.Replace, large)
	api.PUT("/documents/:id/acl", handler.JSON(http.StatusNoContent, h.Documents.SetACL), small)
	api.GET("/documents/:id/versions/:version/file", h.Documents.File)

	api.GET("/admin/failures", handler.JSON(http.StatusOK, h.Documents.Failures))
	api.POST("/admin/failures/:id/retry", handler.JSON(http.StatusNoContent, h.Documents.Retry), small)
	api.PUT("/admin/groups/:id/members/:user", handler.JSON(http.StatusNoContent, h.Admin.SetMember(true)), small)
	api.DELETE("/admin/groups/:id/members/:user", handler.JSON(http.StatusNoContent, h.Admin.SetMember(false)), small)
	return e
}

// Ops serves only the health routes, without authentication.
func Ops(h *handler.Health) *echo.Echo {
	e := echo.New()
	e.HTTPErrorHandler = middleware.ErrorHandler
	e.GET("/livez", h.Live)
	e.GET("/readyz", h.Ready)
	return e
}
