// Package cache keeps short-lived copies in Redis. Every failure is a miss, so callers never
// depend on it. A nil *Cache is valid and always misses.
package cache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"enterprise-rag-platform/backend/internal/lib/breaker"
)

const (
	callTimeout = 100 * time.Millisecond
	dropTimeout = 2 * time.Second
	maxValue    = 64 << 10
	failures    = 5
	cooldown    = 5 * time.Second
	prefix      = "rag:cache:"
)

type Cache struct {
	client  redis.UniversalClient
	breaker *breaker.Breaker
}

func New(client redis.UniversalClient, now func() time.Time) *Cache {
	return &Cache{client: client, breaker: breaker.New(failures, cooldown, now)}
}

// Key hashes its parts, so no question or name appears in Redis keys.
func Key(kind string, tenant uuid.UUID, parts ...any) (string, error) {
	data, err := json.Marshal(parts)
	sum := sha256.Sum256(data)
	return prefix + kind + ":" + tenant.String() + ":" + hex.EncodeToString(sum[:]), err
}

func tag(tenant, document uuid.UUID) string {
	return prefix + "doc:" + tenant.String() + ":" + document.String()
}

func (c *Cache) Get(ctx context.Context, key string) (value []byte, ok bool) {
	if c == nil {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	err := c.breaker.Do(func() (err error) {
		value, err = c.client.Get(ctx, key).Bytes()
		if errors.Is(err, redis.Nil) {
			return nil
		}
		ok = err == nil
		return err
	})
	return value, ok && err == nil
}

// Set stores a value. The documents are those whose text is in it, so that Drop can find it.
func (c *Cache) Set(ctx context.Context, key string, value []byte, ttl time.Duration, tenant uuid.UUID, documents ...uuid.UUID) {
	if c == nil || ttl <= 0 || len(value) > maxValue {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callTimeout)
	defer cancel()
	_ = c.breaker.Do(func() error {
		_, err := c.client.TxPipelined(ctx, func(p redis.Pipeliner) error {
			for _, d := range documents { // First the tags, so that no value exists without them.
				p.SAdd(ctx, tag(tenant, d), key)
				p.Expire(ctx, tag(tenant, d), 2*ttl)
			}
			p.Set(ctx, key, value, ttl)
			return nil
		})
		return err
	})
}

// Drop removes every value that holds text of the document.
func (c *Cache) Drop(ctx context.Context, tenant, document uuid.UUID) error {
	if c == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, dropTimeout)
	defer cancel()
	t := tag(tenant, document)
	keys, err := c.client.SMembers(ctx, t).Result()
	if err != nil {
		return err
	}
	return c.client.Del(ctx, append(keys, t)...).Err()
}
