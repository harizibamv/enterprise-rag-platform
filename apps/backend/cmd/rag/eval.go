package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/corpus"
	"enterprise-rag-platform/backend/internal/database"
	"enterprise-rag-platform/backend/internal/lib/embed"
	"enterprise-rag-platform/backend/internal/lib/telemetry"
	"enterprise-rag-platform/backend/internal/repository"
	"enterprise-rag-platform/backend/internal/server"
	"enterprise-rag-platform/backend/internal/service"
)

// evaluate measures retrieval for every live generation, or for one. It needs the seeded corpus.
func evaluate(ctx context.Context, cfg *config.Config, only int64, asJSON bool, out io.Writer) error {
	log := zerolog.Nop()
	stores, err := server.OpenStores(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = stores.Close(context.WithoutCancel(ctx)) }()
	e := &service.Evaluator{DB: stores.DB, Retriever: server.NewRetriever(cfg, stores, telemetry.NewMetrics())}
	e.Retriever.Cache = nil // Every method pays for its own question vector.
	var generations []repository.Generation
	if err := stores.DB.InSystem(log.WithContext(ctx), func(tx pgx.Tx) (err error) {
		if e.Tenant, err = repository.TenantByExternalID(ctx, tx, demoTenant); err != nil {
			return fmt.Errorf("the demo company is missing, run seed first: %w", err)
		}
		generations, err = repository.LiveGenerations(ctx, tx)
		return err
	}); err != nil {
		return err
	}
	_, questions := corpus.Generate()
	var scores []service.RetrievalScore
	for _, g := range generations {
		if only != 0 && g.ID != only {
			continue
		}
		for _, m := range service.Methods {
			m.Opt.Generation = g.ID
			s, err := e.Retrieval(ctx, questions, m.Name, m.Opt)
			if err != nil {
				return fmt.Errorf("generation %d, %s: %w", g.ID, m.Name, err)
			}
			scores = append(scores, s)
		}
	}
	if len(scores) == 0 {
		return errors.New("no such live generation")
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(scores)
	}
	_, _ = fmt.Fprintf(out, "Reranker: %s. %d questions, %d with an answer.\n\n", cfg.Rerank.Provider, len(questions), scores[0].Answerable)
	_, _ = fmt.Fprintln(out, "| Generation | Model | Chunking | Method | Recall@10 | MRR@10 | p50 ms | p95 ms | Leaks | Degraded |\n|---|---|---|---|---|---|---|---|---|---|")
	leaks := 0
	for _, s := range scores {
		leaks += s.Leaks
		_, _ = fmt.Fprintf(out, "| %d | %.40s | %s | %s | %.3f | %.3f | %.1f | %.1f | %d | %d |\n", s.Generation, s.Model, s.Strategy, s.Method, s.Recall, s.MRR, ms(s.P50), ms(s.P95), s.Leaks, s.Degraded)
	}
	if leaks > 0 {
		return fmt.Errorf("%d passages were returned to people who may not read them", leaks)
	}
	return nil
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// index manages generations. It needs the owner's credentials, because a generation is a partition.
func index(ctx context.Context, cfg *config.Config, action, strategy string, generation int64, out io.Writer) error {
	conn, err := database.OwnerConn(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	switch action {
	case "list":
		return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			all, err := repository.LiveGenerations(ctx, tx)
			for _, g := range all {
				_, _ = fmt.Fprintf(out, "%d\tactive=%t\t%s@%s\t%d\t%s\n", g.ID, g.Active, g.Info.Model, g.Info.Version, g.Info.Dims, g.Strategy)
			}
			return err
		})
	case "activate":
		return repository.SwitchGeneration(ctx, conn, generation)
	case "retire":
		return repository.RetireGeneration(ctx, conn, generation)
	case "create":
		if strategy == "" {
			strategy = cfg.Embedding.Strategy
		}
		_, info := embed.FromConfig(cfg.Embedding)
		var id int64
		if err := conn.QueryRow(ctx, "SELECT create_generation($1, $2, $3, $4)", info.Model, info.Version, info.Dims, strategy).Scan(&id); err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, id)
		return err
	}
	return errors.New("usage: rag index --action=list|create [--strategy=structure-v1|fixed-v1]|activate --generation=N|retire --generation=N")
}
