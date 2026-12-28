// Package connector lists documents in outside systems.
//
// A connector for SharePoint, Google Drive or a chat tool implements Connector: List returns every
// item that exists now, with the permissions of the source system translated into principals.
// OAuth tokens, throttling and change cursors stay inside the connector. An item whose
// permissions cannot be read must be reported in Skipped, never listed with a guessed ACL.
package connector

import (
	"context"
	"io"

	"enterprise-rag-platform/backend/internal/model"
)

type Item struct {
	ID       string // stable within the source
	Filename string
	Title    string
	ACL      model.ACL
	Hash     []byte // SHA-256 of the content
	Open     func() (io.ReadCloser, error)
}

type Listing struct {
	Items map[string]Item
	// Skipped items exist but cannot be ingested. They must not be mistaken for deleted ones.
	Skipped map[string]string // ID to reason code
}

type Connector interface {
	Kind() string
	Name() string
	// List must fail when it cannot see the whole source. A partial list looks like deletions.
	List(ctx context.Context, tenant string) (Listing, error)
}
