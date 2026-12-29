// Package model holds the types shared by handlers, services and repositories.
package model

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"time"

	"github.com/google/uuid"
)

const (
	RoleMember = "member"
	RoleAdmin  = "admin"

	// EveryonePrincipal matches every active user of a tenant.
	EveryonePrincipal = "org:all"
)

// Classification levels. A user may read a document only when their clearance is at least as high.
const (
	Public int16 = iota
	Internal
	Confidential
	Restricted
)

// User is the verified caller. It is read from PostgreSQL for every request, so a removed
// group affects the next request.
type User struct {
	TenantID  uuid.UUID
	ID        uuid.UUID
	Role      string
	Clearance int16
	Groups    []string
}

// Principals lists every name under which this user can be granted access.
func (u User) Principals() []string {
	out := make([]string, 0, len(u.Groups)+2)
	out = append(out, EveryonePrincipal, "usr:"+u.ID.String())
	for _, g := range u.Groups {
		out = append(out, "grp:"+g)
	}
	return out
}

type userKey struct{}

func WithUser(ctx context.Context, u User) context.Context {
	return context.WithValue(ctx, userKey{}, u)
}

func UserFrom(ctx context.Context) (User, bool) {
	u, ok := ctx.Value(userKey{}).(User)
	return u, ok
}

// ACL says who may read a document.
type ACL struct {
	Principals     []string `json:"principals" validate:"required,min=1,max=500,dive,max=100"`
	Classification int16    `json:"classification" validate:"min=0,max=3"`
}

var principalPattern = regexp.MustCompile(`^(org:all|grp:[a-z0-9][a-z0-9_-]{0,62}|usr:[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12})$`)

// Normalise sorts and removes duplicates, and reports whether every principal is well formed.
func (a *ACL) Normalise() bool {
	slices.Sort(a.Principals)
	a.Principals = slices.Compact(a.Principals)
	return len(a.Principals) > 0 && !slices.ContainsFunc(a.Principals, func(p string) bool { return !principalPattern.MatchString(p) })
}

// Allows is the reference rule: the SQL filters must agree with it.
func (a ACL) Allows(u User) bool {
	if a.Classification > u.Clearance {
		return false
	}
	return slices.ContainsFunc(u.Principals(), func(p string) bool { return slices.Contains(a.Principals, p) })
}

// Lifecycle states of a document version.
const (
	StateDiscovered = "DISCOVERED"
	StateIngesting  = "INGESTING"
	StateProcessing = "PROCESSING"
	StateChunking   = "CHUNKING"
	StateEmbedding  = "EMBEDDING"
	StateIndexed    = "INDEXED"
	StateFailed     = "FAILED"
	StateRetrying   = "RETRYING"
	StateDeleted    = "DELETED"
	StateSuperseded = "SUPERSEDED"
)

type Document struct {
	ID             uuid.UUID  `json:"id"`
	Title          string     `json:"title"`
	Classification int16      `json:"classification"`
	ActiveVersion  *int       `json:"active_version"`
	LatestVersion  int        `json:"latest_version"`
	State          string     `json:"state"`
	ErrorCode      *string    `json:"error_code,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
	CreatedBy      *uuid.UUID `json:"-"`
}

// Page is one page of a keyset-paginated list.
type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// Task topics and queues.
const (
	TopicIngest    = "doc.ingest"
	TopicParse     = "doc.parse"
	TopicChunk     = "doc.chunk"
	TopicEmbed     = "doc.embed"
	TopicPublish   = "doc.publish"
	TopicDelete    = "doc.delete"
	TopicPropagate = "acl.propagate"
	TopicReindex   = "doc.reindex"

	QueueCritical  = "critical"
	QueueIngest    = "ingest"
	QueueEmbed     = "embed"
	QueueEmbedBulk = "embed_bulk"
)

// Task is the payload of every queued message. It holds IDs only.
type Task struct {
	Schema       int       `json:"schema"`
	TenantID     uuid.UUID `json:"tenant_id"`
	DocumentID   uuid.UUID `json:"document_id"`
	Version      int       `json:"version,omitempty"`
	GenerationID int64     `json:"generation_id,omitempty"`
	TraceParent  string    `json:"trace_parent,omitempty"`
}

type OutboxMessage struct {
	ID      int64
	Key     uuid.UUID
	Queue   string
	Topic   string
	Payload json.RawMessage
	// Delay is what remains until the message is due, by the database clock.
	Delay time.Duration
}
