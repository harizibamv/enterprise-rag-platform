package llm

import (
	"context"
	"errors"
	"net/http"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"enterprise-rag-platform/backend/internal/config"
)

// Anthropic calls the Claude API. Every call costs money, so use it only through Capped.
type Anthropic struct {
	client anthropic.Client
	cfg    config.LLM
}

// NewAnthropic turns off the SDK's own retries: the caller retries once and counts the cost.
func NewAnthropic(cfg config.LLM, opts ...option.RequestOption) *Anthropic {
	opts = append([]option.RequestOption{option.WithAPIKey(cfg.AnthropicAPIKey), option.WithMaxRetries(0), option.WithRequestTimeout(cfg.Timeout)}, opts...)
	return &Anthropic{client: anthropic.NewClient(opts...), cfg: cfg}
}

func (a *Anthropic) Model() string  { return a.cfg.Model }
func (a *Anthropic) External() bool { return true }

func (a *Anthropic) Stream(ctx context.Context, req Request, onText func(string) error) (Result, error) {
	var messages []anthropic.MessageParam
	for _, t := range req.History {
		messages = append(messages, anthropic.NewUserMessage(anthropic.NewTextBlock(t.Question)), anthropic.NewAssistantMessage(anthropic.NewTextBlock(t.Answer)))
	}
	messages = append(messages, anthropic.NewUserMessage(anthropic.NewTextBlock(req.Prompt)))
	// Thinking is always on for this model and counts towards MaxTokens. Effort controls it.
	stream := a.client.Messages.NewStreaming(ctx, anthropic.MessageNewParams{
		Model: a.cfg.Model, MaxTokens: int64(req.MaxTokens),
		System:       []anthropic.TextBlockParam{{Text: req.System}},
		OutputConfig: anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffort(a.cfg.Effort)},
		Messages:     messages,
	})
	defer func() { _ = stream.Close() }()
	var message anthropic.Message
	for stream.Next() {
		event := stream.Current()
		if err := message.Accumulate(event); err != nil {
			return Result{}, &Error{Code: "bad_stream"}
		}
		if delta, ok := event.AsAny().(anthropic.ContentBlockDeltaEvent); ok {
			if text, ok := delta.Delta.AsAny().(anthropic.TextDelta); ok {
				if err := onText(text.Text); err != nil {
					return Result{}, err
				}
			}
		}
	}
	res := Result{Stop: StopEnd, InputTokens: int(message.Usage.InputTokens), OutputTokens: int(message.Usage.OutputTokens)}
	if err := stream.Err(); err != nil {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		var api *anthropic.Error
		if errors.As(err, &api) {
			retry := api.StatusCode == http.StatusRequestTimeout || api.StatusCode == http.StatusTooManyRequests || api.StatusCode >= http.StatusInternalServerError
			return res, (&Error{Code: "api", Retryable: retry}).with(api.StatusCode)
		}
		return res, &Error{Code: "network", Retryable: true}
	}
	switch message.StopReason {
	case anthropic.StopReasonRefusal:
		res.Stop = StopRefusal
	case anthropic.StopReasonMaxTokens:
		res.Stop = StopMaxTokens
	case anthropic.StopReasonEndTurn, anthropic.StopReasonStopSequence:
	default:
		return res, &Error{Code: "unexpected_stop"}
	}
	return res, nil
}
