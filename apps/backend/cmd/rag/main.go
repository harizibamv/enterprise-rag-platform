// Command rag is every process of the platform. The first argument selects the mode, so that
// the API, each worker type and migrations start, scale and fail separately.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/database"
	"enterprise-rag-platform/backend/internal/lib/auth"
	"enterprise-rag-platform/backend/internal/lib/queue"
	"enterprise-rag-platform/backend/internal/lib/telemetry"
	"enterprise-rag-platform/backend/internal/server"
)

const usage = `usage: rag <mode>

  api                         serve HTTP
  worker --role=maintenance   run background work
  migrate                     apply database migrations
  token --org=ORG --sub=USER  print a local development token
  health                      exit 0 when the local process is ready`

// Containers are stopped with SIGTERM, terminals with an interrupt.
var stopSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals...)
	err := run(ctx, os.Args[1:])
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "rag:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	cfg, err := config.Load(os.Environ, os.Getenv)
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	role := flags.String("role", "", "worker role")
	org := flags.String("org", "", "organisation")
	sub := flags.String("sub", "", "subject")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	log := telemetry.NewLogger(cfg.Telemetry, cfg.Env, nil)
	switch args[0] {
	case "api":
		return serve(ctx, cfg, "api")
	case "worker":
		if *role != "maintenance" {
			return fmt.Errorf("unknown worker role %q", *role)
		}
		return serve(ctx, cfg, *role)
	case "migrate":
		from, to, err := database.Migrate(ctx, cfg.Database)
		if err == nil {
			log.Info().Int32("from", from).Int32("to", to).Msg("schema migrated")
		}
		return err
	case "token":
		local, err := auth.NewLocal(cfg.Env, cfg.Auth.LocalSecret, cfg.Auth.LocalTokenTTL, time.Now)
		if err != nil {
			return err
		}
		token, err := local.Issue(auth.Identity{Organisation: *org, Subject: *sub})
		if err == nil {
			fmt.Println(token)
		}
		return err
	case "health":
		return checkHealth(ctx, cfg.Server.MetricsPort)
	default:
		return errors.New(usage)
	}
}

func checkHealth(ctx context.Context, port int) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("http://127.0.0.1:%d/readyz", port), nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("not ready: %s", res.Status)
	}
	return nil
}

// serve runs one long-lived mode until a signal arrives or a component fails.
func serve(ctx context.Context, cfg *config.Config, mode string) error {
	cfg.Telemetry.ServiceName += "-" + mode
	log := telemetry.NewLogger(cfg.Telemetry, cfg.Env, nil)
	stopTracing, err := telemetry.StartTracing(ctx, cfg.Telemetry)
	if err != nil {
		return err
	}
	stores, err := server.OpenStores(ctx, cfg)
	if err != nil {
		return errors.Join(err, stopTracing(context.WithoutCancel(ctx)))
	}
	metrics := telemetry.NewMetrics()
	steps := []server.Step{} // in shutdown order
	fail := func(err error) error {
		steps = append(steps, server.Step{Name: "stores", Stop: stores.Close}, server.Step{Name: "tracing", Stop: stopTracing})
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.Server.ShutdownTimeout)
		defer cancel()
		return errors.Join(err, server.Shutdown(stopCtx, steps...))
	}

	apiErrs := make(<-chan error)
	switch mode {
	case "api":
		verifier, err := auth.New(cfg)
		if err != nil {
			return fail(err)
		}
		api, err := server.StartHTTP(ctx, server.Address(cfg.Server.Port), server.NewAPI(cfg, stores, verifier, metrics, log),
			cfg.Server.ReadTimeout, cfg.Server.WriteTimeout, cfg.Server.IdleTimeout)
		if err != nil {
			return fail(err)
		}
		apiErrs = api.Errs
		steps = append(steps, server.Step{Name: "http", Stop: api.Stop})
	case "maintenance":
		steps = append(steps, server.Step{Name: "maintenance", Stop: startMaintenance(ctx, stores, metrics, log)})
	}
	ops, err := server.StartHTTP(ctx, server.Address(cfg.Server.MetricsPort), server.NewOps(stores, metrics), 10*time.Second, 10*time.Second, time.Minute)
	if err != nil {
		return fail(err)
	}
	steps = append(steps, server.Step{Name: "ops", Stop: ops.Stop})
	log.Info().Str("mode", mode).Msg("started")

	select {
	case <-ctx.Done():
		log.Info().Msg("stopping")
		err = nil
	case err = <-apiErrs:
	case err = <-ops.Errs:
	}
	err = fail(err)
	log.Info().Msg("stopped")
	return err
}

// startMaintenance runs the outbox relay and the periodic jobs, and returns a function that drains them.
func startMaintenance(parent context.Context, s *server.Stores, m *telemetry.Metrics, log zerolog.Logger) func(context.Context) error {
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent)) // Stops in shutdown order, not on the signal.
	relay := queue.NewRelay(s.DB, s.Redis, m, log)
	var wg sync.WaitGroup
	wg.Go(func() { relay.Run(ctx) })
	every := func(interval time.Duration, name string, job func(context.Context) error) {
		wg.Go(func() {
			tick := time.NewTicker(interval)
			defer tick.Stop()
			for {
				if err := job(ctx); err != nil && ctx.Err() == nil {
					log.Error().Err(err).Str("job", name).Msg("maintenance job failed")
				}
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
			}
		})
	}
	every(5*time.Second, "outbox_stats", relay.Observe)
	every(time.Hour, "partitions", func(ctx context.Context) error {
		_, err := s.DB.Pool.Exec(ctx, "SELECT maintain_partitions(now())")
		return err
	})
	return func(stop context.Context) error {
		cancel()
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
			return nil
		case <-stop.Done():
			return stop.Err()
		}
	}
}
