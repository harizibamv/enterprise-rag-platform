// Package queue moves committed outbox messages to Asynq.
package queue

import (
	"context"
	"errors"
	"time"

	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/database"
	"enterprise-rag-platform/backend/internal/lib/telemetry"
	"enterprise-rag-platform/backend/internal/repository"
)

const (
	relayBatch    = 200
	relayInterval = 200 * time.Millisecond
	// Business retries live in PostgreSQL. These cover only a handler that could not record its result.
	deliveryRetries = 25
	taskTimeout     = 10 * time.Minute
)

// NewRedis applies short timeouts, because every use of Redis has a fallback.
func NewRedis(cfg config.Redis) *redis.Client {
	return redis.NewClient(&redis.Options{
		Addr: cfg.Address, Password: cfg.Password, DB: cfg.DB,
		DialTimeout: time.Second, ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second, MaxRetries: 1,
		ContextTimeoutEnabled: true,
	})
}

type Relay struct {
	db      *database.Database
	client  *asynq.Client
	metrics *telemetry.Metrics
	log     zerolog.Logger
}

func NewRelay(db *database.Database, client redis.UniversalClient, m *telemetry.Metrics, log zerolog.Logger) *Relay {
	return &Relay{db: db, client: asynq.NewClientFromRedisClient(client), metrics: m, log: log}
}

// Run dispatches until ctx ends.
func (r *Relay) Run(ctx context.Context) {
	tick := time.NewTicker(relayInterval)
	defer tick.Stop()
	for ctx.Err() == nil {
		n, err := r.DispatchOnce(ctx)
		if err != nil && ctx.Err() == nil {
			r.log.Error().Err(err).Msg("outbox relay failed")
		}
		if n == relayBatch && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
}

// DispatchOnce sends one batch. A crash between sending and committing sends a message twice:
// the outbox key is the task ID, so Asynq rejects it or the idempotent handler absorbs it.
func (r *Relay) DispatchOnce(ctx context.Context) (sent int, err error) {
	err = r.db.InSystem(ctx, func(tx pgx.Tx) error {
		messages, err := repository.ClaimOutbox(ctx, tx, relayBatch)
		if err != nil {
			return err
		}
		ids := make([]int64, 0, len(messages))
		var sendErr error
		for _, m := range messages {
			_, sendErr = r.client.EnqueueContext(ctx, asynq.NewTask(m.Topic, m.Payload),
				asynq.TaskID(m.Key.String()), asynq.Queue(m.Queue), asynq.ProcessIn(m.Delay),
				asynq.MaxRetry(deliveryRetries), asynq.Timeout(taskTimeout))
			if errors.Is(sendErr, asynq.ErrTaskIDConflict) {
				sendErr = nil
			}
			if sendErr != nil {
				break
			}
			ids = append(ids, m.ID)
		}
		if len(ids) > 0 {
			if err := repository.MarkDispatched(ctx, tx, ids); err != nil {
				return err
			}
		}
		sent = len(ids)
		if sent == 0 && sendErr != nil {
			return sendErr
		}
		return nil // Keep what was sent. The next round reports a lasting error.
	})
	return sent, err
}

// Observe updates the backlog gauges.
func (r *Relay) Observe(ctx context.Context) error {
	return r.db.InSystem(ctx, func(tx pgx.Tx) error {
		pending, oldest, err := repository.OutboxStats(ctx, tx)
		if err == nil {
			r.metrics.OutboxPending.Set(float64(pending))
			r.metrics.OutboxAge.Set(oldest.Seconds())
		}
		return err
	})
}
