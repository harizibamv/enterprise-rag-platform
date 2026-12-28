// Package embed turns text into vectors. Vectors are only ever compared with vectors from an
// embedder with the same Info.
package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode"

	"enterprise-rag-platform/backend/internal/config"
)

type Info struct {
	Model   string
	Version string
	Dims    int
}

// Purpose matters because some models expect a prefix on questions.
type Purpose int

const (
	Passage Purpose = iota
	Question
)

type Embedder interface {
	Info() Info
	Embed(ctx context.Context, purpose Purpose, texts []string) ([][]float32, error)
}

// PermanentError means that repeating the request cannot help.
type PermanentError struct{ Reason string }

func (e *PermanentError) Error() string { return "embedding rejected: " + e.Reason }

// Registry finds the embedder of an index generation. It never substitutes another model.
type Registry struct{ all map[Info]Embedder }

func NewRegistry(all ...Embedder) *Registry {
	r := &Registry{all: map[Info]Embedder{}}
	for _, e := range all {
		r.all[e.Info()] = e
	}
	return r
}

func (r *Registry) For(info Info) (Embedder, error) {
	if e, ok := r.all[info]; ok {
		return e, nil
	}
	return nil, fmt.Errorf("no embedder is configured for %s version %s with %d dimensions", info.Model, info.Version, info.Dims)
}

// The local model. The revision is part of its identity.
const (
	BGEModel    = "BAAI/bge-small-en-v1.5"
	bgeDims     = 384
	bgeQuestion = "Represent this sentence for searching relevant passages: "
)

func FromConfig(cfg config.Embedding) (*Registry, Info) {
	all := []Embedder{NewFake("v1"), NewFake("v2")}
	def := all[0].Info()
	if cfg.URL != "" {
		tei := NewTEI(cfg.URL, Info{Model: BGEModel, Version: cfg.Revision, Dims: bgeDims}, cfg.Batch, cfg.Timeout)
		all = append(all, tei)
		if cfg.Provider == "tei" {
			def = tei.Info()
		}
	}
	return NewRegistry(all...), def
}

// Fake hashes words into a vector. Texts are close when they share words, not meaning.
type Fake struct{ info Info }

func NewFake(version string) *Fake {
	return &Fake{Info{Model: "fake-hash", Version: version, Dims: 384}}
}

func (f *Fake) Info() Info { return f.info }

func (f *Fake) Embed(ctx context.Context, _ Purpose, texts []string) ([][]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i] = f.vector(t)
	}
	return out, nil
}

func (f *Fake) vector(text string) []float32 {
	v := make([]float32, f.info.Dims)
	for _, w := range Words(text) {
		h := fnv.New64a()
		_, _ = io.WriteString(h, f.info.Version+w)
		sum := h.Sum64()
		sign := float32(1)
		if sum>>63 == 1 {
			sign = -1
		}
		v[sum%uint64(len(v))] += sign
	}
	return Normalise(v)
}

// Normalise scales to length 1. A text without words gets a fixed direction, because cosine
// distance to a zero vector is undefined.
func Normalise(v []float32) []float32 {
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		v[0] = 1
		return v
	}
	n := float32(1 / math.Sqrt(sum))
	for i := range v {
		v[i] *= n
	}
	return v
}

var stop = map[string]bool{}

func init() {
	for _, w := range strings.Fields("a an and are as at be been but by can could do does did for from had has have how i if in into is it its may me my no not of on or our shall should so than that the their them then there these they this those to under up was we were what when where which who whom why will with would you your") {
		stop[w] = true
	}
}

// Words lower-cases, drops common words and removes plain plural endings.
func Words(text string) []string {
	fields := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	out := fields[:0]
	for _, w := range fields {
		if stop[w] {
			continue
		}
		if len(w) > 4 && strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") {
			w = w[:len(w)-1]
		}
		out = append(out, w)
	}
	return out
}

// TEI calls a local Hugging Face Text Embeddings Inference server.
type TEI struct {
	url    string
	info   Info
	batch  int
	client *http.Client
}

func NewTEI(url string, info Info, batch int, timeout time.Duration) *TEI {
	return &TEI{url: strings.TrimSuffix(url, "/"), info: info, batch: batch, client: &http.Client{Timeout: timeout}}
}

func (t *TEI) Info() Info { return t.info }

func (t *TEI) Embed(ctx context.Context, purpose Purpose, texts []string) ([][]float32, error) {
	out := make([][]float32, 0, len(texts))
	for start := 0; start < len(texts); start += t.batch {
		inputs := texts[start:min(start+t.batch, len(texts))]
		if purpose == Question {
			prefixed := make([]string, len(inputs))
			for i, s := range inputs {
				prefixed[i] = bgeQuestion + s
			}
			inputs = prefixed
		}
		var vectors [][]float32
		// The server cuts long inputs silently unless told not to. An error is better than lost text.
		if err := PostJSON(ctx, t.client, t.url+"/embed", map[string]any{"inputs": inputs, "normalize": true, "truncate": purpose == Question}, &vectors); err != nil {
			return nil, err
		}
		if len(vectors) != len(inputs) {
			return nil, fmt.Errorf("embedding server returned %d vectors for %d texts", len(vectors), len(inputs))
		}
		for _, v := range vectors {
			if len(v) != t.info.Dims {
				return nil, &PermanentError{fmt.Sprintf("got %d dimensions, want %d", len(v), t.info.Dims)}
			}
		}
		out = append(out, vectors...)
	}
	return out, nil
}

// Verify checks that the server runs the model that this service believes it runs.
func (t *TEI) Verify(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.url+"/info", nil)
	if err != nil {
		return err
	}
	var info struct {
		Model    string  `json:"model_id"`
		Revision *string `json:"model_sha"`
	}
	if err := do(t.client, req, &info); err != nil {
		return err
	}
	if info.Model != t.info.Model || info.Revision == nil || *info.Revision != t.info.Version {
		return errors.New("the embedding server runs a different model or revision than configured")
	}
	return nil
}

const maxResponse = 32 << 20

// PostJSON is shared with the reranker client.
func PostJSON(ctx context.Context, c *http.Client, url string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	return do(c, req, out)
}

func do(c *http.Client, req *http.Request, out any) error {
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		// The body can quote the input, so only the status is kept.
		if res.StatusCode == http.StatusUnprocessableEntity || res.StatusCode == http.StatusRequestEntityTooLarge || res.StatusCode == http.StatusBadRequest {
			return &PermanentError{res.Status}
		}
		return fmt.Errorf("model server returned %s", res.Status)
	}
	return json.NewDecoder(io.LimitReader(res.Body, maxResponse)).Decode(out)
}
