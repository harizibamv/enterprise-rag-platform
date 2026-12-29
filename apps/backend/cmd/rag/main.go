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
	"enterprise-rag-platform/backend/internal/corpus"
	"enterprise-rag-platform/backend/internal/database"
	"enterprise-rag-platform/backend/internal/lib/auth"
	"enterprise-rag-platform/backend/internal/lib/embed"
	"enterprise-rag-platform/backend/internal/lib/llm"
	"enterprise-rag-platform/backend/internal/lib/parse"
	"enterprise-rag-platform/backend/internal/lib/queue"
	"enterprise-rag-platform/backend/internal/lib/telemetry"
	"enterprise-rag-platform/backend/internal/repository"
	"enterprise-rag-platform/backend/internal/server"
	"enterprise-rag-platform/backend/internal/service"
)

const usage = `usage: rag <mode>

  api                         serve HTTP
  worker --role=ROLE          run background work: ingest, embed or maintenance
  migrate                     apply database migrations
  token --org=ORG --sub=USER  print a local development token
  seed                        create the demo company, users and documents
  eval [--generation=N]       measure retrieval on the demo questions
  index --action=ACTION       manage index generations: list, create, activate or retire
  demo --api=URL              show permissions, updates and honest replies on the demo company
  load --action=ACTION        test under load: fill or ask
  corpus --out=DIR            write the synthetic documents to a folder
  parse FILENAME              internal: parse standard input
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
	// This mode handles hostile files, so it starts without configuration or secrets.
	if args[0] == "parse" && len(args) == 2 {
		os.Exit(parse.ChildMain(args[1], os.Stdin, os.Stdout))
	}
	cfg, err := config.Load(os.Environ, os.Getenv)
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	role := flags.String("role", "", "worker role")
	org := flags.String("org", "", "organisation")
	out := flags.String("out", "", "output folder")
	action := flags.String("action", "", "index action")
	strategy := flags.String("strategy", "", "chunking strategy")
	generation := flags.Int64("generation", 0, "index generation")
	asJSON := flags.Bool("json", false, "print JSON")
	var opt loadOptions
	flags.IntVar(&opt.Documents, "documents", 100, "documents to add")
	flags.IntVar(&opt.PerMinute, "per-minute", 0, "documents per minute, 0 for no limit")
	flags.IntVar(&opt.Rate, "rate", 0, "questions per second")
	flags.DurationVar(&opt.Duration, "duration", time.Minute, "length of the test")
	flags.StringVar(&opt.API, "api", "http://localhost:18600", "address of the API")
	flags.StringVar(&opt.Metrics, "metrics", "http://localhost:18601/metrics", "metrics of the API")
	sub := flags.String("sub", "", "subject")
	if err := flags.Parse(args[1:]); err != nil {
		return err
	}
	log := telemetry.NewLogger(cfg.Telemetry, cfg.Env, nil)
	switch args[0] {
	case "api":
		return serve(ctx, cfg, "api")
	case "worker":
		if _, ok := queue.Roles[*role]; !ok && *role != "maintenance" {
			return fmt.Errorf("unknown worker role %q", *role)
		}
		return serve(ctx, cfg, *role)
	case "migrate":
		return migrate(ctx, cfg, log)
	case "seed":
		return seed(ctx, cfg)
	case "eval":
		return evaluate(ctx, cfg, *generation, *asJSON, os.Stdout)
	case "index":
		return index(ctx, cfg, *action, *strategy, *generation, os.Stdout)
	case "demo":
		return demo(ctx, cfg, opt.API, os.Stdout)
	case "load":
		return load(ctx, cfg, *action, opt, os.Stdout)
	case "corpus":
		if *out == "" {
			return errors.New("--out is required")
		}
		docs, _ := corpus.Generate()
		return corpus.Write(*out, docs)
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

func migrate(ctx context.Context, cfg *config.Config, log zerolog.Logger) error {
	from, to, err := database.Migrate(ctx, cfg.Database)
	if err != nil {
		return err
	}
	log.Info().Int32("from", from).Int32("to", to).Msg("schema migrated")
	conn, err := database.OwnerConn(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	_, info := embed.FromConfig(cfg.Embedding)
	return database.EnsureGeneration(ctx, conn, info.Model, info.Version, info.Dims, cfg.Embedding.Strategy)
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
		provider, err := llm.FromConfig(cfg.LLM)
		if err != nil {
			return fail(err)
		}
		api, err := server.StartHTTP(ctx, server.Address(cfg.Server.Port), server.NewAPI(cfg, stores, verifier, provider, metrics, log),
			cfg.Server.ReadTimeout, cfg.Server.WriteTimeout, cfg.Server.IdleTimeout)
		if err != nil {
			return fail(err)
		}
		apiErrs = api.Errs
		steps = append(steps, server.Step{Name: "http", Stop: api.Stop})
	default:
		ingest, err := server.NewIngest(cfg, stores, metrics, log)
		if err != nil {
			return fail(err)
		}
		if mode == "maintenance" {
			steps = append(steps, server.Step{Name: mode, Stop: startMaintenance(ctx, cfg, stores, ingest, metrics, log)})
			break
		}
		stop, err := queue.StartWorker(stores.Redis, mode, cfg.Ingest.Concurrency, cfg.Server.ShutdownTimeout*2/3, ingest.Handle, log)
		if err != nil {
			return fail(err)
		}
		steps = append(steps, server.Step{Name: mode, Stop: stop})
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
func startMaintenance(parent context.Context, cfg *config.Config, s *server.Stores, ingest *service.Ingest, m *telemetry.Metrics, log zerolog.Logger) func(context.Context) error {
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
	every(max(time.Second, cfg.Ingest.SweepAfter/4), "sweep", ingest.Sweep)
	if cfg.Ingest.WatchRoot != "" {
		sync := server.NewSync(cfg, s, m, log)
		every(cfg.Ingest.SyncInterval, "source_sync", func(ctx context.Context) error {
			return service.EachTenant(ctx, s.DB, func(t repository.Tenant) error {
				res, err := sync.Run(ctx, t)
				if res.Created+res.Updated+res.Permissions+res.Deleted > 0 {
					log.Info().Str("tenant_id", t.ID.String()).Int("created", res.Created).Int("updated", res.Updated).Int("permissions", res.Permissions).Int("deleted", res.Deleted).Msg("source synchronised")
				}
				return err
			})
		})
	}
	upkeep := &service.Maintenance{DB: s.DB, Blobs: s.Blobs, Metrics: m, Log: log}
	every(cfg.Ingest.ReconcileEach, "reconcile", func(ctx context.Context) error {
		_, err := upkeep.Reconcile(ctx)
		return err
	})
	every(time.Hour, "retention", upkeep.Expire)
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
