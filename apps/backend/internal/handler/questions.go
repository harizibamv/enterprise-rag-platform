package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"enterprise-rag-platform/backend/internal/errs"
	"enterprise-rag-platform/backend/internal/model"
	"enterprise-rag-platform/backend/internal/service"
	"enterprise-rag-platform/backend/internal/validation"
)

// eventTimeout is the time a client has to accept one event. It replaces the server's
// WriteTimeout, which would cut a long answer.
const eventTimeout = 15 * time.Second

type Questions struct {
	Service *service.Questions
}

type askRequest struct {
	ConversationID string `json:"conversation_id" validate:"omitempty,uuid"`
	Question       string `json:"question" validate:"required,max=8000"`
}

func (r *askRequest) Validate() error { return validation.Struct(r) }

type answerResponse struct {
	service.Meta
	Answer    string           `json:"answer"`
	Citations []model.Citation `json:"citations"`
	service.Done
}

// Ask streams server-sent events, or returns one JSON object to clients that accept only JSON.
func (h *Questions) Ask(c echo.Context) error {
	req := new(askRequest)
	if err := validation.BindAndValidate(c, req); err != nil {
		return err
	}
	q := service.Question{Text: req.Question}
	if req.ConversationID != "" {
		q.Conversation = uuid.MustParse(req.ConversationID)
	}
	ctx, user := c.Request().Context(), caller(c)
	rc := http.NewResponseController(c.Response())
	extend := func() error {
		err := rc.SetWriteDeadline(time.Now().Add(eventTimeout))
		if errors.Is(err, http.ErrNotSupported) {
			return nil
		}
		return err
	}
	if strings.HasPrefix(c.Request().Header.Get(echo.HeaderAccept), echo.MIMEApplicationJSON) {
		out := answerResponse{Citations: []model.Citation{}}
		var answer strings.Builder
		var failed *service.Failure
		if err := h.Service.Ask(ctx, user, q, func(event any) error {
			switch e := event.(type) {
			case service.Meta:
				out.Meta = e
			case service.Token:
				answer.WriteString(e.Text)
			case model.Citation:
				out.Citations = append(out.Citations, e)
			case service.Done:
				out.Done = e
			case service.Failure:
				failed = &e
			}
			return ctx.Err()
		}); err != nil {
			return err
		}
		if err := extend(); err != nil {
			return err
		}
		if failed != nil {
			return errs.Unavailable(1)
		}
		out.Answer = answer.String()
		return c.JSON(http.StatusOK, out)
	}
	return h.Service.Ask(ctx, user, q, func(event any) error {
		if err := extend(); err != nil {
			return err
		}
		res := c.Response()
		if !res.Committed {
			res.Header().Set(echo.HeaderContentType, "text/event-stream")
			res.Header().Set(echo.HeaderCacheControl, "no-store")
			res.Header().Set("X-Accel-Buffering", "no")
			res.WriteHeader(http.StatusOK)
		}
		data, err := json.Marshal(event) // JSON has no raw line breaks, so one data line is enough.
		if err != nil {
			return err
		}
		if _, err := res.Write([]byte("event: " + eventName(event) + "\ndata: " + string(data) + "\n\n")); err != nil {
			return err
		}
		return rc.Flush()
	})
}

func eventName(event any) string {
	switch event.(type) {
	case service.Meta:
		return "meta"
	case service.Token:
		return "token"
	case model.Citation:
		return "citation"
	case service.Done:
		return "done"
	}
	return "error"
}

func (h *Questions) Conversations(ctx context.Context, u model.User, req *listRequest) (model.Page[model.Conversation], error) {
	before, limit := req.page()
	return h.Service.Conversations(ctx, u, before, limit)
}

// Echo does not fill embedded types that are not exported, so the fields are repeated here.
type messagesRequest struct {
	ID     string `param:"id" json:"-" validate:"required,uuid"`
	Cursor string `query:"cursor" json:"-" validate:"omitempty,uuid"`
	Limit  int    `query:"limit" json:"-" validate:"min=0,max=100"`
}

func (r *messagesRequest) Validate() error { return validation.Struct(r) }

func (h *Questions) Messages(ctx context.Context, u model.User, req *messagesRequest) (model.Page[model.Message], error) {
	before, limit := (&listRequest{Cursor: req.Cursor, Limit: req.Limit}).page()
	return h.Service.Messages(ctx, u, uuid.MustParse(req.ID), before, limit)
}

type feedbackRequest struct {
	ID      string `param:"id" json:"-" validate:"required,uuid"`
	Rating  int16  `json:"rating" validate:"required,oneof=-1 1"`
	Comment string `json:"comment" validate:"max=2000"`
}

func (r *feedbackRequest) Validate() error { return validation.Struct(r) }

func (h *Questions) Feedback(ctx context.Context, u model.User, req *feedbackRequest) (any, error) {
	return nil, h.Service.Feedback(ctx, u, uuid.MustParse(req.ID), req.Rating, req.Comment)
}
