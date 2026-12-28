// Package breaker stops calls to a dependency that keeps failing.
package breaker

import (
	"context"
	"errors"
	"sync"
	"time"
)

var ErrOpen = errors.New("circuit breaker is open")

// Breaker opens after Threshold failures in a row. After Cooldown it lets one trial call through.
type Breaker struct {
	threshold int
	cooldown  time.Duration
	now       func() time.Time

	mu        sync.Mutex
	failures  int
	openUntil time.Time
	trial     bool
}

func New(threshold int, cooldown time.Duration, now func() time.Time) *Breaker {
	return &Breaker{threshold: threshold, cooldown: cooldown, now: now}
}

// Allow returns ErrOpen or nil. After nil, the caller must call Record exactly once.
func (b *Breaker) Allow() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failures < b.threshold {
		return nil
	}
	if b.trial || b.now().Before(b.openUntil) {
		return ErrOpen
	}
	b.trial = true
	return nil
}

// Record counts the outcome. A call the user cancelled says nothing about the dependency.
func (b *Breaker) Record(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.trial = false
	switch {
	case err == nil:
		b.failures = 0
	case errors.Is(err, context.Canceled):
	default:
		b.failures++
		if b.failures >= b.threshold {
			b.openUntil = b.now().Add(b.cooldown)
		}
	}
}

func (b *Breaker) Do(fn func() error) error {
	if err := b.Allow(); err != nil {
		return err
	}
	err := errors.New("panic")
	defer func() { b.Record(err) }()
	err = fn()
	return err
}
