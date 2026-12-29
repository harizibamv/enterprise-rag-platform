// Package llm hides the language model behind one interface. The model gets no tools, and its
// output is untrusted text.
package llm

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"unicode/utf8"

	"enterprise-rag-platform/backend/internal/config"
)

type Turn struct {
	Question, Answer string
}

type Request struct {
	System    string
	History   []Turn
	Prompt    string
	MaxTokens int
}

// Reasons why a model stopped.
const (
	StopEnd       = "end"
	StopMaxTokens = "max_tokens"
	StopRefusal   = "refusal"
)

type Result struct {
	Stop         string
	InputTokens  int
	OutputTokens int
}

type Provider interface {
	Model() string
	// External means that prompts leave this system.
	External() bool
	// Stream calls onText for each piece of the answer. An error from onText ends the stream.
	Stream(ctx context.Context, req Request, onText func(string) error) (Result, error)
}

// Error says whether another attempt can help. It never holds prompt or answer text.
type Error struct {
	Code      string
	Retryable bool
}

func (e *Error) Error() string { return "model call failed: " + e.Code }

// ErrCap means that the run has no tokens or money left. No call was made.
var ErrCap = errors.New("the token or cost cap of this run is reached")

func FromConfig(cfg config.LLM) (Provider, error) {
	if cfg.Provider != "anthropic" {
		return &Fake{FirstToken: cfg.FakeFirstToken, PerToken: cfg.FakePerToken}, nil
	}
	if cfg.AnthropicAPIKey == "" {
		return nil, errors.New("ANTHROPIC_API_KEY is not set")
	}
	return NewCapped(NewAnthropic(cfg), cfg), nil
}

// Capped stops calls once a run could exceed its caps. Before each call it reserves the worst
// case, so parallel calls cannot overspend together.
type Capped struct {
	Provider
	cfg config.LLM

	mu     sync.Mutex
	tokens int64
	paise  int64
}

func NewCapped(p Provider, cfg config.LLM) *Capped { return &Capped{Provider: p, cfg: cfg} }

// CostPaise rounds up, so small calls are never counted as free.
func CostPaise(cfg config.LLM, input, output int64) int64 {
	return ceilDiv(input*cfg.InputPaisePerM, 1_000_000) + ceilDiv(output*cfg.OutputPaisePerM, 1_000_000)
}

func ceilDiv(a, b int64) int64 { return (a + b - 1) / b }

// worstInput overestimates: ordinary text has more than two characters per token.
func worstInput(req Request) int64 {
	n := utf8.RuneCountInString(req.System) + utf8.RuneCountInString(req.Prompt)
	for _, t := range req.History {
		n += utf8.RuneCountInString(t.Question) + utf8.RuneCountInString(t.Answer)
	}
	return int64(math.Ceil(float64(n)/2)) + 200
}

func (c *Capped) Stream(ctx context.Context, req Request, onText func(string) error) (Result, error) {
	in, out := worstInput(req), int64(req.MaxTokens)
	tokens, paise := in+out, CostPaise(c.cfg, in, out)
	c.mu.Lock()
	if c.tokens+tokens > c.cfg.RunTokenCap || c.paise+paise > c.cfg.RunCostCapPaise {
		c.mu.Unlock()
		return Result{}, ErrCap
	}
	c.tokens += tokens
	c.paise += paise
	c.mu.Unlock()

	res, err := c.Provider.Stream(ctx, req, onText)
	if err != nil {
		return res, err // The call may have been billed. Keep the whole reservation.
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tokens += int64(res.InputTokens+res.OutputTokens) - tokens
	c.paise += CostPaise(c.cfg, int64(res.InputTokens), int64(res.OutputTokens)) - paise
	return res, nil
}

// Spent returns what the run has used or reserved.
func (c *Capped) Spent() (tokens, paise int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tokens, c.paise
}

func (e *Error) with(status int) *Error { e.Code = fmt.Sprintf("%s_%d", e.Code, status); return e }
