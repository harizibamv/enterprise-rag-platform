package service

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"enterprise-rag-platform/backend/internal/corpus"
	"enterprise-rag-platform/backend/internal/database"
	"enterprise-rag-platform/backend/internal/model"
	"enterprise-rag-platform/backend/internal/repository"
)

const evalDepth = 10

// Methods are compared on the same questions and the same index.
var Methods = []struct {
	Name string
	Opt  SearchOptions
}{
	{"keyword", SearchOptions{SkipVector: true, SkipRerank: true}},
	{"vector", SearchOptions{SkipKeyword: true, SkipRerank: true}},
	{"hybrid", SearchOptions{SkipRerank: true}},
	{"hybrid+rerank", SearchOptions{}},
}

// RetrievalScore measures one method. It says nothing about generated answers.
type RetrievalScore struct {
	Method     string             `json:"method"`
	Generation int64              `json:"generation"`
	Model      string             `json:"model"`
	Strategy   string             `json:"strategy"`
	Answerable int                `json:"answerable"`
	Recall     float64            `json:"recall_at_10"`
	MRR        float64            `json:"mrr_at_10"`
	ByType     map[string]float64 `json:"recall_by_type"`
	P50        time.Duration      `json:"p50_ns"`
	P95        time.Duration      `json:"p95_ns"`
	// Leaks counts passages that the reference rule says the persona may not read. It must be 0.
	Leaks    int      `json:"leaks"`
	Degraded int      `json:"degraded"`
	Missed   []string `json:"missed"`
}

// Evaluator runs the evaluation questions as their personas against an indexed corpus.
type Evaluator struct {
	DB        *database.Database
	Retriever *Retriever
	Tenant    uuid.UUID
}

// Users loads each persona from the database, with the groups they have there.
func (e *Evaluator) Users(ctx context.Context) (map[string]model.User, error) {
	out := map[string]model.User{}
	err := e.DB.InTenant(ctx, e.Tenant, func(tx pgx.Tx) error {
		for name := range corpus.Personas {
			u, active, err := repository.LoadUser(ctx, tx, e.Tenant, name)
			if err != nil || !active {
				return fmt.Errorf("persona %s is not available: %w", name, err)
			}
			out[name] = u
		}
		return nil
	})
	return out, err
}

func (e *Evaluator) Retrieval(ctx context.Context, questions []corpus.Question, name string, opt SearchOptions) (s RetrievalScore, err error) {
	users, err := e.Users(ctx)
	if err != nil {
		return s, err
	}
	docs, _ := corpus.Generate()
	acls := map[string]model.ACL{}
	for _, d := range docs {
		acls[d.Path] = d.ACL
	}
	paths, err := e.paths(ctx)
	if err != nil {
		return s, err
	}
	s = RetrievalScore{Method: name, ByType: map[string]float64{}}
	perType := map[string]int{}
	var times []time.Duration
	for _, q := range questions {
		start := time.Now()
		got, err := e.Retriever.Retrieve(ctx, users[q.Persona], Standalone(q.Text, q.After), opt)
		if err != nil {
			return s, fmt.Errorf("question %s: %w", q.ID, err)
		}
		times = append(times, time.Since(start))
		s.Generation, s.Model, s.Strategy = got.Generation.ID, got.Generation.Info.Model+"@"+got.Generation.Info.Version, got.Generation.Strategy
		if len(got.Degraded) > 0 {
			s.Degraded++
		}
		for _, p := range got.Passages {
			if acl, ok := acls[paths[p.DocumentID]]; ok && !acl.Allows(users[q.Persona]) {
				s.Leaks++
			}
		}
		if q.Type == corpus.Unanswerable || q.Type == corpus.Restricted {
			continue
		}
		s.Answerable++
		perType[q.Type]++
		rank := foundAt(got.Passages, paths, q)
		if rank == 0 {
			s.Missed = append(s.Missed, q.ID)
			continue
		}
		s.Recall++
		s.ByType[q.Type]++
		s.MRR += 1 / float64(rank)
	}
	if s.Answerable > 0 {
		s.Recall /= float64(s.Answerable)
		s.MRR /= float64(s.Answerable)
	}
	for t, n := range perType {
		s.ByType[t] /= float64(n)
	}
	s.P50, s.P95 = Percentile(times, 0.50), Percentile(times, 0.95)
	return s, nil
}

func (e *Evaluator) paths(ctx context.Context) (map[uuid.UUID]string, error) {
	out := map[uuid.UUID]string{}
	err := e.DB.InTenant(ctx, e.Tenant, func(tx pgx.Tx) (err error) {
		out, err = repository.DocumentItems(ctx, tx, e.Tenant)
		return err
	})
	return out, err
}

// foundAt returns the position, from 1, of the first passage that holds the supporting text.
func foundAt(passages []Ranked, paths map[uuid.UUID]string, q corpus.Question) int {
	want := strings.Join(strings.Fields(q.Passage), " ")
	for i, p := range passages[:min(evalDepth, len(passages))] {
		if paths[p.DocumentID] == q.Path && strings.Contains(strings.Join(strings.Fields(p.Text), " "), want) {
			return i + 1
		}
	}
	return 0
}

// Percentile uses the nearest rank. It does not change its input.
func Percentile(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	s := slices.Clone(d)
	slices.Sort(s)
	return s[max(0, int(math.Ceil(p*float64(len(s))))-1)]
}
