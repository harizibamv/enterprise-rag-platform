package breaker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestBreaker(t *testing.T) {
	now := time.Unix(0, 0)
	b := New(2, time.Second, func() time.Time { return now })
	boom := errors.New("boom")
	fail := func() error { return boom }
	ok := func() error { return nil }

	require.ErrorIs(t, b.Do(fail), boom)
	require.ErrorIs(t, b.Do(func() error { return context.Canceled }), context.Canceled)
	require.NoError(t, b.Do(ok), "one failure and a cancellation do not open it")
	require.ErrorIs(t, b.Do(fail), boom)
	require.ErrorIs(t, b.Do(fail), boom)
	require.ErrorIs(t, b.Do(ok), ErrOpen)

	now = now.Add(time.Second)
	require.NoError(t, b.Allow(), "one trial")
	require.ErrorIs(t, b.Allow(), ErrOpen, "only one at a time")
	b.Record(boom)
	require.ErrorIs(t, b.Do(ok), ErrOpen, "a failed trial opens it again")
	now = now.Add(time.Second)
	require.NoError(t, b.Do(ok))
	require.NoError(t, b.Do(ok))
}
