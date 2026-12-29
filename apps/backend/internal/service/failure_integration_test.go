//go:build integration

package service_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/lib/embed"
	"enterprise-rag-platform/backend/internal/lib/llm"
	"enterprise-rag-platform/backend/internal/lib/rerank"
	"enterprise-rag-platform/backend/internal/model"
	"enterprise-rag-platform/backend/internal/repository"
	"enterprise-rag-platform/backend/internal/service"
)

// Many questions are in flight, at every stage, when access is removed. A question that starts
// after the removal must see nothing. The model must not receive the text after it either.
func TestR1_AccessRemovedWhileQuestionsRun(t *testing.T) {
	r := newRig(t)
	c, _ := r.withCache()
	r.upload(lantern)
	r.drain(1)
	lawyer := r.person("lawyer", 3, "legal")
	var removed atomic.Bool
	q := r.questions(&llm.Fake{PerToken: time.Millisecond}, nil)
	q.Cache = c
	var before, after, leaked atomic.Int64
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for ctx.Err() == nil && after.Load() < 40 {
				startedAfter := removed.Load()
				var text strings.Builder
				err := q.Ask(ctx, lawyer, service.Question{Text: lanternQuestion}, func(event any) error {
					if e, ok := event.(service.Token); ok {
						text.WriteString(e.Text)
					}
					return nil
				})
				if err != nil && ctx.Err() == nil {
					t.Error(err)
					return
				}
				found := strings.Contains(text.String(), "100 rupees")
				switch {
				case startedAfter && found:
					leaked.Add(1)
				case startedAfter:
					after.Add(1)
				case found:
					before.Add(1)
				}
			}
		})
	}
	require.Eventually(t, func() bool { return before.Load() >= 20 }, 30*time.Second, 5*time.Millisecond)
	r.exec("DELETE FROM group_members WHERE user_id = $1", lawyer.ID)
	removed.Store(true)
	wg.Wait()
	require.Zero(t, leaked.Load())
	require.GreaterOrEqual(t, after.Load(), int64(40))
	t.Logf("%d answers before the removal, %d empty replies after it", before.Load(), after.Load())
}

type brokenReranker struct{}

func (brokenReranker) Name() string { return "broken" }
func (brokenReranker) Rerank(context.Context, string, []string) ([]float64, error) {
	return nil, errors.New("reranker is down")
}

// Each dependency fails alone, and the whole answer still follows the table in DESIGN.md section 8.
func TestEachDependencyFailsAlone(t *testing.T) {
	r := newRig(t)
	r.upload(lantern)
	r.drain(1)
	cfg := config.Default()
	build := func(rr rerank.Reranker, p llm.Provider) *service.Questions {
		return service.NewQuestions(r.db, r.retriever(r.index(cfg.Retrieval), cfg.Retrieval, rr), p, &cfg, r.ingest.Metrics, time.Now)
	}
	down := errors.New("embedder is down")
	for name, c := range map[string]struct {
		embedder *error
		reranker rerank.Reranker
		model    *llm.Fake
		status   string
		degraded []string
	}{
		"embedding": {&down, rerank.Fake{}, &llm.Fake{}, model.StatusAnswered, []string{service.DegradedVector}},
		"reranker":  {nil, brokenReranker{}, &llm.Fake{}, model.StatusAnswered, []string{service.DegradedRerank}},
		"model":     {nil, rerank.Fake{}, &llm.Fake{Err: &llm.Error{Code: "overloaded", Retryable: true}}, model.StatusSourcesOnly, []string{service.DegradedModel}},
		"all three": {&down, brokenReranker{}, &llm.Fake{Err: &llm.Error{Code: "x"}}, model.StatusSourcesOnly, []string{service.DegradedVector, service.DegradedRerank, service.DegradedModel}},
	} {
		t.Run(name, func(t *testing.T) {
			r.embed.fail.Store(c.embedder)
			defer r.embed.fail.Store(nil)
			a := r.ask(build(c.reranker, c.model), r.user, uuid.Nil, lanternQuestion)
			require.Equal(t, c.status, a.done.Status)
			require.Equal(t, c.degraded, a.done.Degraded)
			require.NotEmpty(t, a.citations)
		})
	}
}

// Fills and activates a second index while questions run, and compares their latency.
func TestBulkReindexDuringLiveQuestions(t *testing.T) {
	r := newRig(t)
	r.ingest.Embedders = embed.NewRegistry(r.embed, embed.NewFake("v2"))
	r.ingest.Batch = 32
	r.upload(lantern)
	const documents = 300
	for i := range documents {
		var text strings.Builder
		for s := range 6 {
			fmt.Fprintf(&text, "# Part %d\n\n", s)
			for range 60 {
				fmt.Fprintf(&text, "w%d ", rand.IntN(5000))
			}
			text.WriteString("\n\n")
		}
		fmt.Fprintf(&text, "# Number\n\nThe copper rule %d ends here.", i)
		r.upload(text.String())
	}
	r.drain(1)
	q := r.questions(&llm.Fake{}, nil)
	ask := func(times *[]time.Duration) {
		start := time.Now()
		a := r.ask(q, r.user, uuid.Nil, lanternQuestion)
		*times = append(*times, time.Since(start))
		require.Equal(t, model.StatusAnswered, a.done.Status)
		require.Empty(t, a.done.Degraded)
		require.Contains(t, a.text, "100 rupees")
	}
	var quiet, busy []time.Duration
	for range 150 {
		ask(&quiet)
	}
	info := embed.NewFake("v2").Info()
	next := int64(r.count("SELECT create_generation($1, $2, $3, 'structure-v1')", info.Model, info.Version, info.Dims))
	_, err := r.maintenance().Reconcile(t.Context())
	require.NoError(t, err)
	finished := make(chan struct{})
	go func() { defer close(finished); r.drain(1) }()
	for running := true; running; {
		ask(&busy)
		select {
		case <-finished:
			running = false
		default:
		}
	}
	require.NoError(t, repository.SwitchGeneration(t.Context(), r.owner, next))
	ask(&busy)
	require.Equal(t, 2*r.count("SELECT count(*) FROM search_entries WHERE generation_id = $1", next), r.count("SELECT count(*) FROM search_entries"))
	p := func(times []time.Duration, share float64) time.Duration {
		slices.Sort(times)
		return times[int(share*float64(len(times)-1))].Round(100 * time.Microsecond)
	}
	require.Greater(t, len(busy), 20, "enough questions ran during the re-index")
	t.Logf("%d documents, %d entries. Before: %d questions, p50 %v, p95 %v. During: %d questions, p50 %v, p95 %v.", documents+1,
		r.count("SELECT count(*) FROM search_entries WHERE generation_id = $1", next), len(quiet), p(quiet, .5), p(quiet, .95), len(busy), p(busy, .5), p(busy, .95))
}
