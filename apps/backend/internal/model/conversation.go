package model

import (
	"time"

	"github.com/google/uuid"
)

// Final states of a question.
const (
	StatusAnswered    = "answered"
	StatusNotFound    = "not_found"
	StatusClarify     = "needs_clarification"
	StatusSourcesOnly = "sources_only"
	// StatusIncomplete is an answer that stopped in the middle.
	StatusIncomplete = "incomplete"
)

type Citation struct {
	Marker     string    `json:"marker"`
	DocumentID uuid.UUID `json:"document_id"`
	Title      string    `json:"title"`
	Version    int       `json:"version"`
	Section    string    `json:"section,omitempty"`
	Page       int       `json:"page,omitempty"`
	Excerpt    string    `json:"excerpt"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type Message struct {
	ID        uuid.UUID  `json:"id"`
	Question  string     `json:"question"`
	Answer    string     `json:"answer"`
	Status    string     `json:"status"`
	Degraded  []string   `json:"degraded"`
	Citations []Citation `json:"citations"`
	// Withheld is true when the reader has lost access to a document behind the answer.
	Withheld  bool      `json:"withheld,omitempty"`
	CreatedAt time.Time `json:"created_at"`

	Standalone       string      `json:"-"`
	ContextDocuments []uuid.UUID `json:"-"`
}

type Conversation struct {
	ID        uuid.UUID `json:"id"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}
