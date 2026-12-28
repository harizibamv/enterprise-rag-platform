// Package server runs a process: it starts components, waits, and stops them in a safe order.
package server

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"
)

// Step is one part of a shutdown.
type Step struct {
	Name string
	Stop func(context.Context) error
}

// Shutdown runs every step in order, even when an earlier one fails, so stores are always closed.
// Order the steps: stop taking work, drain it, then close the stores.
func Shutdown(ctx context.Context, steps ...Step) error {
	var all error
	for _, s := range steps {
		if err := s.Stop(ctx); err != nil {
			all = errors.Join(all, fmt.Errorf("stop %s: %w", s.Name, err))
		}
	}
	return all
}

// HTTP is a server that reports listen errors at start and forces connections closed if draining times out.
type HTTP struct {
	srv  *http.Server
	Addr string
	Errs chan error
}

func StartHTTP(ctx context.Context, addr string, h http.Handler, read, write, idle time.Duration) (*HTTP, error) {
	lis, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", addr, err)
	}
	s := &HTTP{
		srv: &http.Server{
			Handler: h, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: read, WriteTimeout: write, IdleTimeout: idle, MaxHeaderBytes: 64 << 10,
		},
		Addr: lis.Addr().String(), Errs: make(chan error, 1),
	}
	go func() {
		if err := s.srv.Serve(lis); !errors.Is(err, http.ErrServerClosed) {
			s.Errs <- err
		}
	}()
	return s, nil
}

func (s *HTTP) Stop(ctx context.Context) error {
	if err := s.srv.Shutdown(ctx); err != nil {
		return errors.Join(err, s.srv.Close())
	}
	return nil
}
