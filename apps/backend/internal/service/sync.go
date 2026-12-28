package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"

	"enterprise-rag-platform/backend/internal/database"
	"enterprise-rag-platform/backend/internal/lib/connector"
	"enterprise-rag-platform/backend/internal/lib/telemetry"
	"enterprise-rag-platform/backend/internal/repository"
)

// Deletions stop when more than this share of a source disappears at once, beyond a small number
// that is normal. An unmounted folder looks exactly like someone deleting everything.
const (
	maxMissingPercent = 30
	normalDeletions   = 3
)

var ErrSuspiciousListing = errors.New("too many documents disappeared at once")

type Sync struct {
	DB        *database.Database
	Documents *Documents
	Connector connector.Connector
	Metrics   *telemetry.Metrics
	Log       zerolog.Logger
}

type SyncResult struct {
	Created, Updated, Permissions, Deleted, Skipped int
}

// Run compares a source with the index and applies the differences. One run per tenant at a time.
func (s *Sync) Run(ctx context.Context, tenant repository.Tenant) (res SyncResult, err error) {
	conn, err := s.DB.Pool.Acquire(ctx)
	if err != nil {
		return res, err
	}
	defer conn.Release()
	lock := "sync:" + tenant.ID.String() + s.Connector.Name()
	var mine bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock(hashtextextended($1, 0))", lock).Scan(&mine); err != nil || !mine {
		return res, err
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock(hashtextextended($1, 0))", lock)
	}()

	var source uuid.UUID
	var known map[string]repository.SourceItem
	if err := s.DB.InTenant(ctx, tenant.ID, func(tx pgx.Tx) (err error) {
		if source, err = repository.EnsureSource(ctx, tx, tenant.ID, NewID(), s.Connector.Kind(), s.Connector.Name()); err != nil {
			return err
		}
		known, err = repository.SourceItems(ctx, tx, tenant.ID, source)
		return err
	}); err != nil {
		return res, err
	}

	items := 0
	reason := "listing_failed"
	listing, err := s.Connector.List(ctx, tenant.External)
	if err == nil {
		items, reason = len(listing.Items), "apply_failed"
		res, err = s.apply(ctx, tenant.ID, source, known, listing)
		if errors.Is(err, ErrSuspiciousListing) {
			reason = "suspicious_listing"
		}
	}
	failure := ""
	if err != nil {
		failure = reason
		s.Metrics.SourceStopped.WithLabelValues(reason).Inc()
	} else {
		s.Metrics.SourceLastSuccess.WithLabelValues(s.Connector.Kind()).SetToCurrentTime()
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	return res, errors.Join(err, s.DB.InTenant(ctx, tenant.ID, func(tx pgx.Tx) error {
		return repository.RecordSync(ctx, tx, tenant.ID, source, items, failure)
	}))
}

func (s *Sync) apply(ctx context.Context, tenant, source uuid.UUID, known map[string]repository.SourceItem, l connector.Listing) (res SyncResult, err error) {
	res.Skipped = len(l.Skipped)
	var missing []repository.SourceItem
	live := 0
	for id, k := range known {
		if k.Deleted {
			continue
		}
		live++
		_, listed := l.Items[id]
		if _, skipped := l.Skipped[id]; !listed && !skipped {
			missing = append(missing, k)
		}
	}
	if live > 0 && len(missing) == live || len(missing) > normalDeletions && len(missing)*100 > live*maxMissingPercent {
		return res, fmt.Errorf("%w: %d of %d", ErrSuspiciousListing, len(missing), live)
	}

	var all error
	for id, item := range l.Items {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		k, exists := known[id]
		sameText := exists && !k.Deleted && bytes.Equal(k.Hash, item.Hash)
		sameACL := exists && k.Classification == item.ACL.Classification && slices.Equal(k.Principals, item.ACL.Principals)
		if sameText && sameACL {
			continue
		}
		if err := s.put(ctx, tenant, source, k, exists, sameText, sameACL, item); err != nil {
			all = errors.Join(all, fmt.Errorf("item: %w", err))
			continue
		}
		switch {
		case !exists || k.Deleted:
			res.Created++
		case !sameText:
			res.Updated++
		default:
			res.Permissions++
		}
	}
	// A permission file that broke must hide its documents, so they lose access until it is repaired.
	for id, reason := range l.Skipped {
		if k, ok := known[id]; ok && !k.Deleted && reason == "no_permissions" {
			missing = append(missing, k)
		}
	}
	for _, m := range missing {
		if err := s.DB.InTenant(ctx, tenant, func(tx pgx.Tx) error { return repository.DeleteDocument(ctx, tx, tenant, m.Document) }); err != nil {
			all = errors.Join(all, err)
			continue
		}
		res.Deleted++
	}
	return res, all
}

func (s *Sync) put(ctx context.Context, tenant, source uuid.UUID, k repository.SourceItem, exists, sameText, sameACL bool, item connector.Item) error {
	id := k.Document
	if !exists {
		id = NewID()
	}
	undo := func() {}
	v := repository.NewVersion{Document: id, Filename: CleanFilename(item.Filename)}
	if !sameText {
		r, err := item.Open()
		if err != nil {
			return err
		}
		data, err := io.ReadAll(r)
		_ = r.Close()
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data) // The file may have changed since it was listed.
		v.Hash, v.Size = sum[:], int64(len(data))
		if v.BlobKey, undo, err = s.Documents.store(ctx, tenant, id, bytes.NewReader(data)); err != nil {
			return err
		}
	}
	err := s.DB.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		set, err := repository.EnsureACLSet(ctx, tx, tenant, item.ACL.Principals)
		if err != nil {
			return err
		}
		switch {
		case !exists:
			err = repository.InsertDocument(ctx, tx, tenant, repository.NewDocument{ID: id, Source: source, SourceItem: item.ID, Title: item.Title, ACLSet: set, Classification: item.ACL.Classification})
		case k.Deleted:
			err = repository.Restore(ctx, tx, tenant, id, set, item.ACL.Classification)
		case !sameACL:
			err = repository.SetACL(ctx, tx, tenant, id, set, item.ACL.Classification)
		}
		if err != nil || sameText {
			return err
		}
		_, err = repository.AddVersion(ctx, tx, tenant, v)
		return err
	})
	if err != nil {
		undo()
	}
	return err
}
