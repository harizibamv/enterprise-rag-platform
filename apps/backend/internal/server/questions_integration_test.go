//go:build integration

package server_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"enterprise-rag-platform/backend/internal/lib/llm"
	"enterprise-rag-platform/backend/internal/lib/telemetry"
	"enterprise-rag-platform/backend/internal/model"
	"enterprise-rag-platform/backend/internal/repository"
	"enterprise-rag-platform/backend/internal/server"

	"github.com/jackc/pgx/v5"
)

// index runs the queued work of the environment without a worker process.
func (e *env) index() {
	cfg := *e.cfg
	cfg.Ingest.ParseInline = true
	in, err := server.NewIngest(&cfg, e.stores, telemetry.NewMetrics(), zerolog.Nop())
	require.NoError(e.t, err)
	for range 30 {
		var all []model.OutboxMessage
		require.NoError(e.t, e.stores.DB.InSystem(e.t.Context(), func(tx pgx.Tx) (err error) {
			all, err = repository.ClaimOutbox(e.t.Context(), tx, 100)
			for _, m := range all {
				if err == nil {
					err = repository.MarkDispatched(e.t.Context(), tx, []int64{m.ID})
				}
			}
			return err
		}))
		if len(all) == 0 {
			return
		}
		for _, m := range all {
			var task model.Task
			require.NoError(e.t, json.Unmarshal(m.Payload, &task))
			require.NoError(e.t, in.Handle(e.t.Context(), m.Topic, task))
		}
	}
	e.t.Fatal("work never ended")
}

// Boilerplate problem 11: WriteTimeout cut long answers. The answer here takes far longer.
func TestStreamOutlivesTheWriteTimeout(t *testing.T) {
	e := newEnv(t, nil)
	_, agent := e.user(e.tenant("acme"), "acme", "agent", "member", 1, "support")
	e.created(e.upload(agent, "k", "Lantern", "The lantern limit is 100 rupees per order.", 1, "org:all"))
	e.index()
	const writeTimeout = time.Second
	api := server.NewAPI(e.cfg, e.stores, e.local, &llm.Fake{Reply: strings.Repeat("word ", 30) + "[S1]", PerToken: 100 * time.Millisecond}, telemetry.NewMetrics(), zerolog.Nop())
	srv, err := server.StartHTTP(t.Context(), "127.0.0.1:18699", api, writeTimeout, writeTimeout, time.Minute)
	require.NoError(t, err)
	defer func() { _ = srv.Stop(t.Context()) }()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "http://127.0.0.1:18699/api/v1/questions", strings.NewReader(`{"question":"What is the lantern limit per order?"}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+agent)
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	first := time.Since(start)
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	total := time.Since(start)
	require.Greater(t, total, 2*writeTimeout)
	require.Less(t, first, total/2, "events arrive while the answer is written")
	require.Equal(t, "text/event-stream", res.Header.Get("Content-Type"))
	require.True(t, strings.HasPrefix(string(body), "event: meta\n"))
	require.Equal(t, 30, strings.Count(string(body), "word"))
	require.Contains(t, string(body), "event: citation\n")
	require.Contains(t, string(body), `"status":"answered"`)
}

func TestQuestionsOverHTTP(t *testing.T) {
	e := newEnv(t, nil)
	acme := e.tenant("acme")
	_, agent := e.user(acme, "acme", "agent", "member", 1, "support")
	_, other := e.user(acme, "acme", "other", "member", 1, "support")
	e.created(e.upload(agent, "k", "Lantern", "The lantern limit is 100 rupees per order.", 1, "org:all"))
	e.index()
	ask := func(token, body string) (reply, map[string]any) {
		r := e.call("POST", "/api/v1/questions", token, "application/json", strings.NewReader(body), "Accept", "application/json")
		out := map[string]any{}
		require.NoError(t, json.Unmarshal([]byte(r.body), &out))
		return r, out
	}
	r, got := ask(agent, `{"question":"What is the lantern limit per order?"}`)
	require.Equal(t, 200, r.status, r.body)
	require.Contains(t, got["answer"], "100 rupees per order. [S1]")
	require.Len(t, got["citations"], 1)
	conversation, message := got["conversation_id"].(string), got["message_id"].(string)

	for _, bad := range []string{`{}`, `{"question":"  "}`, `{"question":"x","conversation_id":"y"}`, `{"question":"` + strings.Repeat("x", 2001) + `"}`} {
		r, _ = ask(agent, bad)
		require.Equal(t, 400, r.status, bad)
	}
	r, _ = ask(other, `{"question":"And why?","conversation_id":"`+conversation+`"}`)
	require.Equal(t, 404, r.status, "another person's conversation")

	require.Equal(t, 200, e.call("GET", "/api/v1/conversations", agent, "", nil).status)
	require.Contains(t, e.call("GET", "/api/v1/conversations/"+conversation, agent, "", nil).body, "100 rupees")
	require.Equal(t, 404, e.call("GET", "/api/v1/conversations/"+conversation, other, "", nil).status)
	require.Equal(t, 204, e.call("POST", "/api/v1/messages/"+message+"/feedback", agent, "application/json", strings.NewReader(`{"rating":-1,"comment":"wrong"}`)).status)
	require.Equal(t, 404, e.call("POST", "/api/v1/messages/"+message+"/feedback", other, "application/json", strings.NewReader(`{"rating":1}`)).status)
	require.NotContains(t, e.logs.String(), "lantern", "questions and answers are not logged")
}
