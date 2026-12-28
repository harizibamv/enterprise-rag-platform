// Package ratelimit limits requests per user and per tenant in Redis, and falls back to a
// stricter limit inside the process when Redis is down.
package ratelimit

import (
	"context"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"enterprise-rag-platform/backend/internal/lib/breaker"
)

// fallbackShare is the part of the normal limit that each process allows without Redis.
const fallbackShare = 4

// bucket refills continuously. It uses the Redis clock, so all processes agree on the time.
// KEYS: buckets. ARGV: limit per minute for each. It takes from every bucket or from none.
var bucket = redis.NewScript(`
local t = redis.call('TIME')
local now = t[1] * 1000 + math.floor(t[2] / 1000)
local left = {}
for i, key in ipairs(KEYS) do
  local limit = tonumber(ARGV[i])
  local s = redis.call('HMGET', key, 'n', 't')
  local n = math.min(limit, (tonumber(s[1]) or limit) + math.max(0, now - (tonumber(s[2]) or now)) * limit / 60000)
  if n < 1 then return {i, math.ceil((1 - n) * 60000 / limit)} end
  left[i] = n - 1
end
for i, key in ipairs(KEYS) do
  redis.call('HSET', key, 'n', tostring(left[i]), 't', now)
  redis.call('PEXPIRE', key, 120000)
end
return {0, 0}`)

// Rule is one limit. Scope is a fixed label for metrics, and Key identifies the caller.
type Rule struct {
	Scope     string
	Key       string
	PerMinute int
}

type Decision struct {
	Allowed    bool
	Scope      string // the rule that refused
	RetryAfter time.Duration
	Fallback   bool
}

type Limiter struct {
	redis redis.Scripter
	brk   *breaker.Breaker
	now   func() time.Time

	mu     sync.Mutex
	window int64
	counts map[string]int
}

func New(client redis.Scripter, now func() time.Time) *Limiter {
	return &Limiter{redis: client, brk: breaker.New(3, 2*time.Second, now), now: now, counts: map[string]int{}}
}

func (l *Limiter) Allow(ctx context.Context, rules ...Rule) Decision {
	keys, limits := make([]string, len(rules)), make([]any, len(rules))
	for i, r := range rules {
		keys[i], limits[i] = "rl:"+r.Scope+":"+r.Key, r.PerMinute
	}
	var out []int64
	err := l.brk.Do(func() (err error) {
		out, err = bucket.Run(ctx, l.redis, keys, limits...).Int64Slice()
		if err == nil && (len(out) != 2 || out[0] < 0 || out[0] > int64(len(rules))) {
			err = fmt.Errorf("unexpected limiter reply %v", out)
		}
		return err
	})
	if err != nil {
		return l.local(rules)
	}
	if out[0] == 0 {
		return Decision{Allowed: true}
	}
	return Decision{Scope: rules[out[0]-1].Scope, RetryAfter: time.Duration(out[1]) * time.Millisecond}
}

// local counts per calendar minute. The map is emptied every minute, which bounds its size.
func (l *Limiter) local(rules []Rule) Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if w := now.Unix() / 60; w != l.window {
		l.window = w
		clear(l.counts)
	}
	for _, r := range rules {
		if l.counts[r.Scope+r.Key] >= max(1, r.PerMinute/fallbackShare) {
			wait := time.Duration(60-now.Unix()%60) * time.Second
			return Decision{Scope: r.Scope, RetryAfter: wait, Fallback: true}
		}
	}
	for _, r := range rules {
		l.counts[r.Scope+r.Key]++
	}
	return Decision{Allowed: true, Fallback: true}
}

// Seconds rounds up for a Retry-After header.
func Seconds(d time.Duration) int { return max(1, int(math.Ceil(d.Seconds()))) }
