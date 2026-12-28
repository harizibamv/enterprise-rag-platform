package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Boilerplate problem 4, and a second one found while reading: a failed step skipped the rest,
// which left the stores open.
func TestShutdownRunsEveryStepInOrder(t *testing.T) {
	var order []string
	step := func(name string, err error) Step {
		return Step{Name: name, Stop: func(context.Context) error { order = append(order, name); return err }}
	}
	boom := errors.New("boom")
	err := Shutdown(t.Context(), step("http", boom), step("workers", nil), step("stores", nil))
	require.ErrorIs(t, err, boom)
	require.Equal(t, []string{"http", "workers", "stores"}, order)
}

func TestHTTPDrainsRequestsInProgress(t *testing.T) {
	var once sync.Once
	entered, release := make(chan struct{}), make(chan struct{})
	s, err := StartHTTP(t.Context(), "127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		once.Do(func() { close(entered) })
		<-release
		_, _ = io.WriteString(w, "done")
	}), time.Second, 10*time.Second, time.Second)
	require.NoError(t, err)
	body := make(chan string, 1)
	go func() {
		res, err := http.Get("http://" + s.Addr)
		if err != nil {
			body <- err.Error()
			return
		}
		defer func() { _ = res.Body.Close() }()
		b, _ := io.ReadAll(res.Body)
		body <- string(b)
	}()
	<-entered
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop(context.Background()) }()
	require.Eventually(t, func() bool {
		c := http.Client{Timeout: 100 * time.Millisecond}
		res, err := c.Get("http://" + s.Addr)
		if err == nil {
			_ = res.Body.Close()
		}
		return err != nil
	}, 5*time.Second, 10*time.Millisecond, "new connections are refused")
	close(release)
	require.Equal(t, "done", <-body)
	require.NoError(t, <-stopped)
}
