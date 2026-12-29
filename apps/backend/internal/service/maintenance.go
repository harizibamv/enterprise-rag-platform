package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"

	"enterprise-rag-platform/backend/internal/database"
	"enterprise-rag-platform/backend/internal/lib/blob"
	"enterprise-rag-platform/backend/internal/lib/telemetry"
	"enterprise-rag-platform/backend/internal/model"
	"enterprise-rag-platform/backend/internal/repository"
)

const (
	reconcileBatch = 5000
	retentionBatch = 1000
	// A repair that would remove more unknown files than this is more likely a wrong database.
	maxOrphans     = 20
	maxOrphanShare = 0.3
)

// Kinds of difference between the documents and what was derived from them.
const (
	DriftStale       = "stale_entries"
	DriftMissing     = "missing_entries"
	DriftPermissions = "wrong_permissions"
	DriftBlobLeft    = "leftover_blobs"
	DriftBlobLost    = "lost_blobs"
)

var ErrTooManyOrphans = errors.New("too many unknown files; none were removed")

// Maintenance compares the indexes and files with the documents table, repairs them, and removes
// expired data.
type Maintenance struct {
	DB      *database.Database
	Blobs   blob.Store
	Metrics *telemetry.Metrics
	Log     zerolog.Logger

	// unknown holds files without a version from the last run. An upload writes its file before its
	// row, so a file is an orphan only when two runs in a row find it.
	unknown map[string]bool
}

// Drift counts the differences that a run found. Repairs of missing entries continue in the workers.
type Drift map[string]int

// Reconcile must not run twice at the same time on one value.
func (s *Maintenance) Reconcile(ctx context.Context) (Drift, error) {
	total := Drift{}
	next := map[string]bool{}
	err := EachTenant(ctx, s.DB, func(t repository.Tenant) error {
		found := Drift{}
		err := errors.Join(s.entries(ctx, t.ID, found), s.permissions(ctx, t.ID, found), s.files(ctx, t.ID, found, next))
		for kind, n := range found {
			if n == 0 {
				continue
			}
			total[kind] += n
			s.Metrics.Drift.WithLabelValues(kind).Add(float64(n))
			s.Log.Warn().Str("tenant_id", t.ID.String()).Str("kind", kind).Int("count", n).Msg("index differs from documents")
		}
		return err
	})
	s.unknown = next
	return total, err
}

func (s *Maintenance) entries(ctx context.Context, tenant uuid.UUID, found Drift) error {
	return s.DB.InTenant(ctx, tenant, func(tx pgx.Tx) error {
		if err := repository.AllowLongStatements(ctx, tx); err != nil {
			return err
		}
		stale, err := repository.DeleteStaleEntries(ctx, tx, tenant)
		if err != nil {
			return err
		}
		found[DriftStale] = int(stale)
		generations, err := repository.LiveGenerations(ctx, tx)
		if err != nil {
			return err
		}
		queued := map[uuid.UUID]bool{}
		for _, g := range generations {
			tasks, err := repository.IncompleteDocuments(ctx, tx, tenant, g, reconcileBatch)
			if err != nil {
				return err
			}
			if g.Active { // Gaps in a generation under construction are expected.
				found[DriftMissing] = len(tasks)
			}
			for _, t := range tasks {
				if queued[t.DocumentID] {
					continue
				}
				queued[t.DocumentID] = true
				if err := repository.Enqueue(ctx, tx, model.QueueEmbedBulk, model.TopicReindex, t, 0); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *Maintenance) permissions(ctx context.Context, tenant uuid.UUID, found Drift) error {
	var wrong []uuid.UUID
	if err := s.DB.InTenant(ctx, tenant, func(tx pgx.Tx) (err error) {
		if err := repository.AllowLongStatements(ctx, tx); err != nil {
			return err
		}
		wrong, err = repository.WrongPermissions(ctx, tx, tenant, reconcileBatch)
		return err
	}); err != nil {
		return err
	}
	found[DriftPermissions] = len(wrong)
	for _, id := range wrong { // One at a time under the document lock, so a newer change is never overwritten.
		if err := s.DB.InTenant(ctx, tenant, func(tx pgx.Tx) error {
			_, err := repository.PropagateACL(ctx, tx, tenant, id)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Maintenance) files(ctx context.Context, tenant uuid.UUID, found Drift, next map[string]bool) error {
	var known map[string]bool
	// The rows are read before the files, so a file without a row here may just be new.
	if err := s.DB.InTenant(ctx, tenant, func(tx pgx.Tx) (err error) {
		known, err = repository.BlobKeys(ctx, tx, tenant)
		return err
	}); err != nil {
		return err
	}
	var remove, orphans []string
	files, present := 0, map[string]bool{}
	if err := s.Blobs.List(ctx, tenant.String(), func(key string) error {
		files++
		base := strings.TrimSuffix(key, parsedSuffix)
		present[base] = true
		deleted, ok := known[base]
		switch {
		case ok && deleted:
			remove = append(remove, key)
		case !ok && s.unknown[key]:
			orphans = append(orphans, key)
		case !ok:
			next[key] = true
		}
		return nil
	}); err != nil {
		return err
	}
	for key, deleted := range known {
		if !deleted && !present[key] {
			found[DriftBlobLost]++ // Only a backup can repair this.
		}
	}
	var refused error
	if len(orphans) > maxOrphans && float64(len(orphans)) > maxOrphanShare*float64(files) {
		refused = fmt.Errorf("%w: %d of %d", ErrTooManyOrphans, len(orphans), files)
		for _, key := range orphans {
			next[key] = true
		}
	} else {
		remove = append(remove, orphans...)
	}
	found[DriftBlobLeft] = len(remove)
	for _, key := range remove {
		if err := s.Blobs.Delete(ctx, key); err != nil {
			return errors.Join(refused, err)
		}
	}
	return refused
}

// Expire removes data that is older than its retention time.
func (s *Maintenance) Expire(ctx context.Context) error {
	err := EachTenant(ctx, s.DB, func(t repository.Tenant) error {
		for {
			var keys []string
			if err := s.DB.InTenant(ctx, t.ID, func(tx pgx.Tx) (err error) {
				keys, err = repository.ExpireVersions(ctx, tx, t.ID, retentionBatch)
				return err
			}); err != nil {
				return err
			}
			for _, key := range keys { // Reconciliation removes what a crash leaves here.
				if err := errors.Join(s.Blobs.Delete(ctx, key), s.Blobs.Delete(ctx, key+parsedSuffix)); err != nil {
					return err
				}
			}
			if len(keys) < retentionBatch {
				break
			}
		}
		for step, more := 0, true; more; {
			var removed int64
			if err := s.DB.InTenant(ctx, t.ID, func(tx pgx.Tx) (err error) {
				removed, more, err = repository.ExpireRows(ctx, tx, t.ID, step, retentionBatch)
				return err
			}); err != nil {
				return err
			}
			if removed < retentionBatch {
				step++
			}
		}
		return nil
	})
	for removed := int64(retentionBatch); removed == retentionBatch && err == nil; {
		err = s.DB.InSystem(ctx, func(tx pgx.Tx) (e error) {
			removed, e = repository.ExpireOutbox(ctx, tx, retentionBatch)
			return e
		})
	}
	return err
}
