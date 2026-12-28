package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/hibiken/asynq"
	"github.com/redis/go-redis/v9"
	"github.com/rs/zerolog"

	"enterprise-rag-platform/backend/internal/model"
)

// Handler processes one task. An error means "deliver it again".
type Handler func(ctx context.Context, topic string, task model.Task) error

// Roles assigns queues to worker types, so that each can scale alone. Numbers are weights.
var Roles = map[string]map[string]int{
	"ingest": {model.QueueCritical: 6, model.QueueIngest: 3},
	"embed":  {model.QueueEmbed: 9, model.QueueEmbedBulk: 1},
}

// StartWorker consumes the queues of a role. The returned function stops taking work and waits
// for the tasks in progress, up to drain.
func StartWorker(client redis.UniversalClient, role string, concurrency int, drain time.Duration, h Handler, log zerolog.Logger) (func(context.Context) error, error) {
	queues, ok := Roles[role]
	if !ok {
		return nil, fmt.Errorf("unknown worker role %q", role)
	}
	srv := asynq.NewServerFromRedisClient(client, asynq.Config{
		Concurrency: concurrency, Queues: queues, ShutdownTimeout: drain,
		TaskCheckInterval: 200 * time.Millisecond, DelayedTaskCheckInterval: time.Second,
		RetryDelayFunc: func(n int, _ error, _ *asynq.Task) time.Duration {
			return min(time.Second<<min(n, 6), time.Minute)
		},
		Logger: asynqLog{log}, LogLevel: asynq.WarnLevel,
	})
	err := srv.Start(asynq.HandlerFunc(func(ctx context.Context, t *asynq.Task) error {
		var task model.Task
		if err := json.Unmarshal(t.Payload(), &task); err != nil || task.Schema != 1 {
			return fmt.Errorf("unreadable payload for %s: %w", t.Type(), errors.Join(err, asynq.SkipRetry))
		}
		return h(ctx, t.Type(), task)
	}))
	if err != nil {
		return nil, fmt.Errorf("start worker: %w", err)
	}
	return func(context.Context) error { srv.Shutdown(); return nil }, nil
}

type asynqLog struct{ log zerolog.Logger }

func (l asynqLog) Debug(args ...any) { l.log.Debug().Msg(fmt.Sprint(args...)) }
func (l asynqLog) Info(args ...any)  { l.log.Info().Msg(fmt.Sprint(args...)) }
func (l asynqLog) Warn(args ...any)  { l.log.Warn().Msg(fmt.Sprint(args...)) }
func (l asynqLog) Error(args ...any) { l.log.Error().Msg(fmt.Sprint(args...)) }
func (l asynqLog) Fatal(args ...any) { l.log.Fatal().Msg(fmt.Sprint(args...)) }
