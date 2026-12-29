// Package rerank scores passages against a question. It only ever receives passages that the
// user may read.
package rerank

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/lib/embed"
)

type Reranker interface {
	Name() string
	// Rerank returns one score between 0 and 1 for each text, in the same order.
	Rerank(ctx context.Context, question string, texts []string) ([]float64, error)
}

// FromConfig returns nil when reranking is off.
func FromConfig(cfg config.Rerank) Reranker {
	switch cfg.Provider {
	case "fake":
		return Fake{}
	case "tei":
		return NewTEI(cfg.URL, cfg.Timeout)
	}
	return nil
}

// Fake scores by the share of the question's words that a text contains, where rare words among
// the candidates count more. It knows nothing about meaning.
type Fake struct{}

func (Fake) Name() string { return "fake-overlap" }

func (Fake) Rerank(ctx context.Context, question string, texts []string) ([]float64, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	words := map[string]float64{}
	for _, w := range embed.Words(question) {
		words[w] = 0
	}
	sets := make([]map[string]bool, len(texts))
	for i, t := range texts {
		sets[i] = map[string]bool{}
		for _, w := range embed.Words(t) {
			if _, ok := words[w]; ok && !sets[i][w] {
				sets[i][w] = true
				words[w]++
			}
		}
	}
	total := 0.0
	for w, n := range words {
		words[w] = math.Log(1 + (float64(len(texts))+1)/(n+0.5))
		total += words[w]
	}
	out := make([]float64, len(texts))
	if total == 0 {
		return out, nil
	}
	for i, set := range sets {
		for w := range set {
			out[i] += words[w] / total
		}
		out[i] = min(out[i], 1)
	}
	return out, nil
}

// CrossEncoder is the local model that the "models" Compose profile runs.
const (
	CrossEncoder = "cross-encoder/ms-marco-MiniLM-L6-v2"
	teiBatch     = 32
)

// TEI calls a local Text Embeddings Inference server that runs a cross-encoder.
type TEI struct {
	url    string
	client *http.Client
}

func NewTEI(url string, timeout time.Duration) *TEI {
	return &TEI{url: strings.TrimSuffix(url, "/"), client: &http.Client{Timeout: timeout}}
}

func (t *TEI) Name() string { return CrossEncoder }

func (t *TEI) Rerank(ctx context.Context, question string, texts []string) ([]float64, error) {
	out := make([]float64, len(texts))
	for start := 0; start < len(texts); start += teiBatch {
		batch := texts[start:min(start+teiBatch, len(texts))]
		var ranks []struct {
			Index int     `json:"index"`
			Score float64 `json:"score"`
		}
		if err := embed.PostJSON(ctx, t.client, t.url+"/rerank", map[string]any{"query": question, "texts": batch, "truncate": true}, &ranks); err != nil {
			return nil, err
		}
		seen := make([]bool, len(batch))
		for _, r := range ranks {
			if r.Index < 0 || r.Index >= len(batch) || seen[r.Index] || math.IsNaN(r.Score) {
				return nil, fmt.Errorf("rerank server returned an invalid index or score")
			}
			seen[r.Index] = true
			out[start+r.Index] = min(max(r.Score, 0), 1)
		}
		if len(ranks) != len(batch) {
			return nil, fmt.Errorf("rerank server returned %d scores for %d texts", len(ranks), len(batch))
		}
	}
	return out, nil
}
