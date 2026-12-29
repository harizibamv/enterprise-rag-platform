package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel/attribute"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/database"
	"enterprise-rag-platform/backend/internal/errs"
	"enterprise-rag-platform/backend/internal/lib/blob"
	"enterprise-rag-platform/backend/internal/lib/cache"
	"enterprise-rag-platform/backend/internal/lib/chunk"
	"enterprise-rag-platform/backend/internal/lib/embed"
	"enterprise-rag-platform/backend/internal/lib/guard"
	"enterprise-rag-platform/backend/internal/lib/parse"
	"enterprise-rag-platform/backend/internal/lib/telemetry"
	"enterprise-rag-platform/backend/internal/model"
	"enterprise-rag-platform/backend/internal/repository"
	"enterprise-rag-platform/backend/internal/sqlerr"
)

const (
	maxBackoff    = time.Minute
	recordTimeout = 10 * time.Second
	parsedSuffix  = ".parsed.json"
)

// Ingest moves document versions through the lifecycle. Each stage does its work, then saves the
// output, the new state and the next task in one transaction. A killed worker therefore leaves a
// whole stage or nothing, and a repeated task changes nothing.
type Ingest struct {
	DB        *database.Database
	Blobs     blob.Store
	Parser    parse.Parser
	Scanner   guard.Scanner
	Embedders *embed.Registry
	Cache     *cache.Cache
	Config    config.Ingest
	Batch     int
	Metrics   *telemetry.Metrics
	Log       zerolog.Logger
	// Hook is called at named points. Failure tests use it to kill the process there.
	Hook func(point string)
}

// errStale rolls back a stage that another worker has already finished.
var errStale = errors.New("stage already finished")

type stage struct {
	state, next  string
	topic, queue string // the task that follows
	work         func(*Ingest, context.Context, model.Task, repository.Version) (save func(context.Context, pgx.Tx) error, err error)
}

var stages = map[string]stage{
	model.TopicIngest: {model.StateIngesting, model.StateProcessing, model.TopicParse, model.QueueIngest, (*Ingest).validate},
	model.TopicParse:  {model.StateProcessing, model.StateChunking, model.TopicChunk, model.QueueIngest, (*Ingest).parse},
	model.TopicChunk:  {model.StateChunking, model.StateEmbedding, model.TopicEmbed, model.QueueEmbed, (*Ingest).chunk},
	model.TopicEmbed:  {model.StateEmbedding, model.StateEmbedding, model.TopicPublish, model.QueueEmbed, (*Ingest).embed},
}

// resume names the task that continues from a state.
func resume(state string) (queue, topic string) {
	switch state {
	case model.StateProcessing:
		return model.QueueIngest, model.TopicParse
	case model.StateChunking:
		return model.QueueIngest, model.TopicChunk
	case model.StateEmbedding:
		return model.QueueEmbed, model.TopicEmbed
	}
	return model.QueueIngest, model.TopicIngest
}

func (s *Ingest) hook(point string) {
	if s.Hook != nil {
		s.Hook(point)
	}
}

// Handle runs one task. A returned error means that the result could not be recorded, so the
// queue must deliver the task again. Failures of the document itself are recorded and return nil.
func (s *Ingest) Handle(ctx context.Context, topic string, t model.Task) (err error) {
	start := time.Now()
	ctx, span := telemetry.Start(telemetry.Extract(ctx, t.TraceParent), topic,
		attribute.String("tenant_id", t.TenantID.String()), attribute.String("document_id", t.DocumentID.String()), attribute.Int("version", t.Version))
	defer func() {
		telemetry.End(span, err)
		result := "ok"
		if err != nil {
			result = "error"
		}
		s.Metrics.IngestStage.WithLabelValues(topic, result).Observe(time.Since(start).Seconds())
	}()
	log := s.Log.With().Str("trace_id", telemetry.TraceID(ctx)).Str("tenant_id", t.TenantID.String()).Str("document_id", t.DocumentID.String()).Int("version", t.Version).Logger()
	ctx = log.WithContext(ctx)

	switch topic {
	case model.TopicDelete:
		return s.removeBlobs(ctx, t)
	case model.TopicPropagate:
		return s.propagate(ctx, t)
	case model.TopicReindex:
		return s.reindex(ctx, t)
	case model.TopicPublish:
		return s.attempt(ctx, t, model.StateEmbedding, func(ctx context.Context, _ repository.Version) error { return s.publish(ctx, t) })
	}
	st, ok := stages[topic]
	if !ok {
		return fmt.Errorf("unknown topic %q", topic)
	}
	return s.attempt(ctx, t, st.state, func(ctx context.Context, v repository.Version) error {
		s.hook(topic + ":begin")
		save, err := st.work(s, ctx, t, v)
		if err != nil {
			return err
		}
		s.hook(topic + ":worked")
		return s.DB.InTenant(ctx, t.TenantID, func(tx pgx.Tx) error {
			if save != nil {
				if err := save(ctx, tx); err != nil {
					return err
				}
			}
			ok, err := repository.FinishStage(ctx, tx, t, st.state, st.next)
			if err != nil {
				return err
			}
			if !ok {
				return errStale
			}
			return repository.Enqueue(ctx, tx, st.queue, st.topic, t, 0)
		})
	})
}

// attempt claims the stage, runs it, and records a failure with a retry or as a dead letter.
func (s *Ingest) attempt(ctx context.Context, t model.Task, state string, run func(context.Context, repository.Version) error) error {
	var v repository.Version
	err := s.DB.InTenant(ctx, t.TenantID, func(tx pgx.Tx) (err error) {
		v, err = repository.BeginStage(ctx, tx, t, state)
		return err
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	err = run(ctx, v)
	if err == nil || errors.Is(err, errStale) {
		return nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return err // The worker is stopping. This is not an attempt.
	}

	code, permanent := classify(err)
	next := model.StateRetrying
	if permanent || v.Attempts+1 >= s.Config.MaxAttempts {
		next = model.StateFailed
	}
	record, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	detail := "The step failed and will be tried again."
	if permanent {
		detail = err.Error()
	} else if next == model.StateFailed {
		detail = "The step failed too many times."
	}
	zerolog.Ctx(ctx).Warn().Str("state", state).Str("code", code).Str("next", next).Int("attempt", v.Attempts+1).Str("cause", sqlerr.Safe(err)).Msg("ingestion step failed")
	return s.DB.InTenant(record, t.TenantID, func(tx pgx.Tx) error {
		ok, err := repository.FailStage(record, tx, t, state, next, v.Attempts, code, detail)
		if err != nil || !ok {
			return err
		}
		if next == model.StateFailed {
			s.Metrics.IngestFailures.WithLabelValues(code).Inc()
			return nil
		}
		queue, topic := resume(state)
		return repository.Enqueue(record, tx, queue, topic, t, backoff(s.Config.RetryBase, v.Attempts))
	})
}

func backoff(base time.Duration, attempt int) time.Duration {
	d := min(base<<min(attempt, 10), maxBackoff)
	return d/2 + rand.N(d/2+1) // #nosec G404 -- spreads retries, not a secret
}

func classify(err error) (code string, permanent bool) {
	var refused *parse.Error
	var rejected *embed.PermanentError
	switch {
	case errors.As(err, &refused):
		return refused.Code, true
	case errors.As(err, &rejected):
		return "embedding_rejected", true
	case errors.Is(err, blob.ErrNotFound):
		return "content_missing", true
	case errors.Is(err, errEmbedding):
		return "embedding_unavailable", false
	}
	return "internal", false
}

func (s *Ingest) read(ctx context.Context, key string) ([]byte, error) {
	r, err := s.Blobs.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	defer func() { _ = r.Close() }()
	return io.ReadAll(r)
}

func (s *Ingest) validate(ctx context.Context, t model.Task, v repository.Version) (func(context.Context, pgx.Tx) error, error) {
	data, err := s.read(ctx, v.BlobKey)
	if err != nil {
		return nil, err
	}
	infected, err := s.Scanner.Infected(ctx, data)
	if err != nil {
		return nil, err
	}
	if infected {
		return nil, &parse.Error{Code: "malware_detected", Detail: "the malware scanner refused the file"}
	}
	mime, err := parse.Detect(v.Filename, data)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, tx pgx.Tx) error { return repository.SetMIME(ctx, tx, t, mime) }, nil
}

func (s *Ingest) parse(ctx context.Context, _ model.Task, v repository.Version) (func(context.Context, pgx.Tx) error, error) {
	data, err := s.read(ctx, v.BlobKey)
	if err != nil {
		return nil, err
	}
	doc, err := s.Parser(ctx, v.Filename, data)
	if err != nil {
		return nil, err
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	return nil, s.Blobs.Put(ctx, v.BlobKey+parsedSuffix, bytes.NewReader(out))
}

// liveGenerations fails when no generation is active, because then nothing could be published.
func (s *Ingest) liveGenerations(ctx context.Context) (out []repository.Generation, err error) {
	err = s.DB.InSystem(ctx, func(tx pgx.Tx) (err error) {
		out, err = repository.LiveGenerations(ctx, tx)
		return err
	})
	if err == nil && (len(out) == 0 || !out[0].Active) {
		err = errors.New("no index generation is active")
	}
	return out, err
}

func (s *Ingest) chunk(ctx context.Context, t model.Task, v repository.Version) (func(context.Context, pgx.Tx) error, error) {
	data, err := s.read(ctx, v.BlobKey+parsedSuffix)
	if err != nil {
		return nil, err
	}
	var doc parse.Document
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	generations, err := s.liveGenerations(ctx)
	if err != nil {
		return nil, err
	}
	byStrategy := map[string][]chunk.Chunk{}
	for _, g := range generations {
		if byStrategy[g.Strategy] == nil {
			if byStrategy[g.Strategy], err = chunk.Split(&doc, g.Strategy); err != nil {
				return nil, err
			}
		}
	}
	return func(ctx context.Context, tx pgx.Tx) error {
		for strategy, chunks := range byStrategy {
			flagged, err := repository.SaveChunks(ctx, tx, t, strategy, chunks)
			if err != nil {
				return err
			}
			s.Metrics.Flagged.Add(float64(flagged))
		}
		if b := doc.Blocks[0]; b.Kind == parse.Heading {
			return repository.SetSourceTitle(ctx, tx, t, b.Text)
		}
		return nil
	}, nil
}

var errEmbedding = errors.New("embedding service failed")

func (s *Ingest) embed(ctx context.Context, t model.Task, _ repository.Version) (func(context.Context, pgx.Tx) error, error) {
	generations, err := s.liveGenerations(ctx)
	if err != nil {
		return nil, err
	}
	for _, g := range generations {
		if err := s.embedFor(ctx, t, g); err != nil {
			if !g.Active { // A generation under construction must not hold back live documents.
				zerolog.Ctx(ctx).Warn().Int64("generation_id", g.ID).Str("cause", sqlerr.Safe(err)).Msg("generation under construction skipped")
				continue
			}
			return nil, err
		}
	}
	return nil, nil
}

// embedFor saves every batch, so a retry continues where the last attempt stopped.
func (s *Ingest) embedFor(ctx context.Context, t model.Task, g repository.Generation) error {
	embedder, err := s.Embedders.For(g.Info)
	if err != nil {
		return err
	}
	for {
		var chunks []repository.ChunkText
		if err := s.DB.InTenant(ctx, t.TenantID, func(tx pgx.Tx) (err error) {
			chunks, err = repository.ChunksWithoutEmbedding(ctx, tx, t, g, s.Batch)
			return err
		}); err != nil || len(chunks) == 0 {
			return err
		}
		texts := make([]string, len(chunks))
		for i, c := range chunks {
			texts[i] = c.Text
		}
		vectors, err := embedder.Embed(ctx, embed.Passage, texts)
		if err != nil {
			return fmt.Errorf("%w: %w", errEmbedding, err)
		}
		if err := s.DB.InTenant(ctx, t.TenantID, func(tx pgx.Tx) error {
			return repository.SaveEmbeddings(ctx, tx, t, g, chunks, vectors)
		}); err != nil {
			return err
		}
	}
}

// publish makes a version searchable. The old rows leave and the new rows arrive in the same
// transaction, so every snapshot sees exactly one version.
func (s *Ingest) publish(ctx context.Context, t model.Task) error {
	s.hook(model.TopicPublish + ":begin")
	var lag time.Duration
	published := false
	err := s.DB.InTenant(ctx, t.TenantID, func(tx pgx.Tx) error {
		if err := repository.LockGenerationsShared(ctx, tx); err != nil {
			return err
		}
		active, err := repository.LockDocument(ctx, tx, t.TenantID, t.DocumentID)
		if errors.Is(err, pgx.ErrNoRows) {
			return errStale // Deleted. The delete transaction has already set the state.
		}
		if err != nil {
			return err
		}
		if active > t.Version {
			_, err := repository.FinishStage(ctx, tx, t, model.StateEmbedding, model.StateSuperseded)
			return err
		}
		generations, err := repository.LiveGenerations(ctx, tx)
		if err != nil {
			return err
		}
		for _, g := range generations {
			complete, err := repository.ReplaceEntries(ctx, tx, t, g)
			if err != nil {
				return err
			}
			switch {
			case complete:
			case g.Active: // The active generation changed since the embedding step.
				return errNotEmbedded
			default:
				if err := repository.RemoveEntries(ctx, tx, t, g); err != nil {
					return err
				}
			}
		}
		if lag, err = repository.Activate(ctx, tx, t); err != nil {
			return err
		}
		ok, err := repository.FinishStage(ctx, tx, t, model.StateEmbedding, model.StateIndexed)
		if err == nil && !ok {
			return errStale
		}
		published = true
		s.hook(model.TopicPublish + ":worked")
		return err
	})
	if err == nil && published {
		s.Metrics.IngestLag.Observe(lag.Seconds())
		zerolog.Ctx(ctx).Info().Dur("lag_ms", lag).Msg("version published")
	}
	return err
}

var errNotEmbedded = errors.New("embeddings for the active generation are missing")

func (s *Ingest) propagate(ctx context.Context, t model.Task) error {
	var lag time.Duration
	err := s.DB.InTenant(ctx, t.TenantID, func(tx pgx.Tx) (err error) {
		lag, err = repository.PropagateACL(ctx, tx, t.TenantID, t.DocumentID)
		return err
	})
	if err == nil {
		s.Metrics.ACLLag.Observe(lag.Seconds())
	}
	return err
}

// reindex adds the live version of a document to every generation that lacks it. It fills new
// generations and repairs damage. The document stays searchable meanwhile.
func (s *Ingest) reindex(ctx context.Context, t model.Task) error {
	generations, err := s.liveGenerations(ctx)
	if err != nil {
		return err
	}
	for _, g := range generations {
		var needed bool
		var v repository.Version
		if err := s.DB.InTenant(ctx, t.TenantID, func(tx pgx.Tx) (err error) {
			if needed, err = repository.IsIncomplete(ctx, tx, t, g); err == nil && needed {
				v.BlobKey, v.Filename, err = repository.VersionBlob(ctx, tx, t.TenantID, t.DocumentID, t.Version)
			}
			return err
		}); err != nil {
			return err
		}
		if !needed {
			continue
		}
		if err := s.fill(ctx, t, v, g); err != nil {
			if code, permanent := classify(err); permanent { // Reconciliation keeps reporting the gap.
				zerolog.Ctx(ctx).Error().Int64("generation_id", g.ID).Str("code", code).Msg("document cannot be indexed again")
				continue
			}
			return err
		}
	}
	return nil
}

func (s *Ingest) fill(ctx context.Context, t model.Task, v repository.Version, g repository.Generation) error {
	save, err := s.chunk(ctx, t, v)
	if errors.Is(err, blob.ErrNotFound) { // The parsed copy is lost, so make it again.
		if _, err = s.parse(ctx, t, v); err == nil {
			save, err = s.chunk(ctx, t, v)
		}
	}
	if err != nil {
		return err
	}
	if err := s.DB.InTenant(ctx, t.TenantID, func(tx pgx.Tx) error { return save(ctx, tx) }); err != nil {
		return err
	}
	if err := s.embedFor(ctx, t, g); err != nil {
		return err
	}
	return s.DB.InTenant(ctx, t.TenantID, func(tx pgx.Tx) error {
		if err := repository.LockGenerationsShared(ctx, tx); err != nil {
			return err
		}
		active, err := repository.LockDocument(ctx, tx, t.TenantID, t.DocumentID)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && active != t.Version {
			return nil // Deleted or replaced meanwhile. The new version is indexed on its own.
		}
		if err != nil {
			return err
		}
		_, err = repository.ReplaceEntries(ctx, tx, t, g)
		return err
	})
}

// removeBlobs finishes a deletion. The indexes were cleared by the delete transaction itself.
func (s *Ingest) removeBlobs(ctx context.Context, t model.Task) error {
	var keys []string
	err := s.DB.InTenant(ctx, t.TenantID, func(tx pgx.Tx) (err error) {
		if err := repository.ScrubMessages(ctx, tx, t.DocumentID); err != nil {
			return err
		}
		keys, err = repository.DeletedBlobs(ctx, tx, t.TenantID, t.DocumentID)
		return err
	})
	err = errors.Join(err, s.Cache.Drop(ctx, t.TenantID, t.DocumentID))
	for _, key := range keys {
		err = errors.Join(err, s.Blobs.Delete(ctx, key), s.Blobs.Delete(ctx, key+parsedSuffix))
	}
	return err
}

const sweepBatch = 500

// EachTenant runs fn for every tenant, and continues after an error.
func EachTenant(ctx context.Context, db *database.Database, fn func(repository.Tenant) error) error {
	var tenants []repository.Tenant
	if err := db.InSystem(ctx, func(tx pgx.Tx) (err error) {
		tenants, err = repository.Tenants(ctx, tx)
		return err
	}); err != nil {
		return err
	}
	var all error
	for _, t := range tenants {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fn(t); err != nil {
			all = errors.Join(all, fmt.Errorf("tenant %s: %w", t.ID, err))
		}
	}
	return all
}

// Sweep re-emits work that stopped moving, for example after Redis lost its queues.
func (s *Ingest) Sweep(ctx context.Context) error {
	failed := 0
	err := EachTenant(ctx, s.DB, func(tenant repository.Tenant) error {
		return s.DB.InTenant(ctx, tenant.ID, func(tx pgx.Tx) error {
			stalled, err := repository.ClaimStalled(ctx, tx, tenant.ID, s.Config.SweepAfter, sweepBatch)
			if err != nil {
				return err
			}
			for _, v := range stalled {
				queue, topic := resume(v.State)
				if err := repository.Enqueue(ctx, tx, queue, topic, v.Task, 0); err != nil {
					return err
				}
				s.Log.Warn().Str("tenant_id", tenant.ID.String()).Str("document_id", v.Task.DocumentID.String()).Int("version", v.Task.Version).Str("state", v.State).Msg("stalled version restarted")
			}
			n, err := repository.CountFailed(ctx, tx, tenant.ID)
			failed += n
			return err
		})
	})
	if err == nil {
		s.Metrics.DeadLetters.Set(float64(failed))
	}
	return err
}

// Failures lists dead letters that an administrator may read.
func (s *Documents) Failures(ctx context.Context, u model.User, before uuid.UUID, limit int) (page model.Page[model.Document], err error) {
	if u.Role != model.RoleAdmin {
		return page, errs.Forbidden()
	}
	err = s.readable(ctx, u, func(tx pgx.Tx, sets []int64) (err error) {
		page.Items, err = repository.FailedDocuments(ctx, tx, u, sets, before, limit+1)
		return err
	})
	paginate(&page, limit, documentID)
	return page, err
}

// Retry sends a dead letter back to the stage where it failed.
func (s *Documents) Retry(ctx context.Context, u model.User, id uuid.UUID) error {
	return s.db.InTenant(ctx, u.TenantID, func(tx pgx.Tx) error {
		if err := managed(ctx, tx, u, id); err != nil {
			return err
		}
		version, state, err := repository.Requeue(ctx, tx, u.TenantID, id)
		if err != nil {
			return err
		}
		queue, topic := resume(state)
		if err := repository.Enqueue(ctx, tx, queue, topic, model.Task{TenantID: u.TenantID, DocumentID: id, Version: version}, 0); err != nil {
			return err
		}
		return repository.Audit(ctx, tx, u, NewID(), "document.retry", id.String(), map[string]any{"version": version})
	})
}
