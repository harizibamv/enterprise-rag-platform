package ratelimit

import (
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// Without Redis the service neither stops nor becomes unlimited.
func TestFallbackIsStricterNotUnlimited(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", MaxRetries: -1, DialTimeout: 200 * time.Millisecond})
	t.Cleanup(func() { _ = client.Close() })
	now := time.Unix(120, 0)
	l := New(client, func() time.Time { return now })
	rule := Rule{Scope: "user", Key: "u1", PerMinute: 8}
	for range 2 {
		d := l.Allow(t.Context(), rule)
		require.True(t, d.Allowed)
		require.True(t, d.Fallback)
	}
	d := l.Allow(t.Context(), rule)
	require.False(t, d.Allowed)
	require.Equal(t, "user", d.Scope)
	require.Equal(t, time.Minute, d.RetryAfter)
	require.True(t, l.Allow(t.Context(), Rule{Scope: "user", Key: "u2", PerMinute: 8}).Allowed, "other users are not affected")
	now = now.Add(time.Minute)
	require.True(t, l.Allow(t.Context(), rule).Allowed)
}
