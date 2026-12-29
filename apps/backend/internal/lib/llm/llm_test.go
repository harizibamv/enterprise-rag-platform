package llm

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/stretchr/testify/require"

	"enterprise-rag-platform/backend/internal/config"
)

func discard(string) error { return nil }

func TestCapStopsParallelOverspending(t *testing.T) {
	cfg := config.Default().LLM
	cfg.RunTokenCap = 5000
	var calls atomic.Int32
	c := NewCapped(&Fake{Reply: "ok", Seen: func(Request) { calls.Add(1) }, Err: &Error{Code: "x"}}, cfg)
	var wg sync.WaitGroup
	var capped atomic.Int32
	c.Provider = failing{&calls}
	for range 20 {
		wg.Go(func() {
			if _, err := c.Stream(t.Context(), Request{MaxTokens: 1000}, discard); errors.Is(err, ErrCap) {
				capped.Add(1)
			}
		})
	}
	wg.Wait()
	require.Equal(t, int32(4), calls.Load(), "each call reserves 1200 tokens, and a failed call keeps them")
	require.Equal(t, int32(16), capped.Load())
}

type failing struct{ calls *atomic.Int32 }

func (failing) Model() string  { return "m" }
func (failing) External() bool { return true }
func (f failing) Stream(context.Context, Request, func(string) error) (Result, error) {
	f.calls.Add(1)
	return Result{}, &Error{Code: "x"}
}

func TestCapSettlesToRealUsageAndCostRoundsUp(t *testing.T) {
	cfg := config.Default().LLM
	c := NewCapped(&Fake{Reply: "one two"}, cfg)
	_, err := c.Stream(t.Context(), Request{MaxTokens: 1000}, discard)
	require.NoError(t, err)
	tokens, paise := c.Spent()
	require.Equal(t, int64(2), tokens)
	require.Equal(t, int64(1), paise)
	cfg.RunCostCapPaise = 1
	_, err = NewCapped(&Fake{}, cfg).Stream(t.Context(), Request{MaxTokens: 100_000}, discard)
	require.ErrorIs(t, err, ErrCap)
}

// The real client against a local server that speaks the streaming format. No call leaves the machine.
func TestAnthropicStream(t *testing.T) {
	event := func(name, data string) string { return "event: " + name + "\ndata: " + data + "\n\n" }
	stream := func(stop string) string {
		return event("message_start", `{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-opus-5-6","content":[],"stop_reason":null,"usage":{"input_tokens":50,"output_tokens":1}}}`) +
			event("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
			event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Rs 100"}}`) +
			event("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" [S1]"}}`) +
			event("content_block_stop", `{"type":"content_block_stop","index":0}`) +
			event("message_delta", fmt.Sprintf(`{"type":"message_delta","delta":{"stop_reason":%q},"usage":{"output_tokens":7}}`, stop)) +
			event("message_stop", `{"type":"message_stop"}`)
	}
	var status int
	var reply, body string
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		b := new(strings.Builder)
		_, _ = fmt.Fprint(b, r.ContentLength)
		buf := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(buf)
		body = string(buf)
		w.Header().Set("Content-Type", map[bool]string{true: "text/event-stream", false: "application/json"}[status == 200])
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, reply)
	}))
	defer srv.Close()
	cfg := config.Default().LLM
	cfg.AnthropicAPIKey = "test"
	a := NewAnthropic(cfg, option.WithBaseURL(srv.URL))
	for stop, want := range map[string]string{"end_turn": StopEnd, "max_tokens": StopMaxTokens, "refusal": StopRefusal} {
		status, reply = 200, stream(stop)
		var text string
		res, err := a.Stream(t.Context(), Request{System: "sys", Prompt: "p", MaxTokens: 256, History: []Turn{{"q", "a"}}}, func(s string) error { text += s; return nil })
		require.NoError(t, err)
		require.Equal(t, "Rs 100 [S1]", text)
		require.Equal(t, Result{want, 50, 7}, res)
	}
	require.Contains(t, body, `"effort":"low"`)
	for _, unsupported := range []string{"temperature", "budget_tokens", `"tools"`} {
		require.NotContains(t, body, unsupported)
	}
	for code, retry := range map[int]bool{400: false, 401: false, 429: true, 529: true} {
		status, reply, hits = code, `{"type":"error","error":{"type":"x","message":"secret prompt text"}}`, 0
		_, err := a.Stream(t.Context(), Request{Prompt: "p", MaxTokens: 256}, discard)
		var e *Error
		require.ErrorAs(t, err, &e)
		require.Equal(t, retry, e.Retryable, code)
		require.NotContains(t, err.Error(), "secret")
		require.Equal(t, 1, hits, "the SDK must not retry by itself")
	}
}
