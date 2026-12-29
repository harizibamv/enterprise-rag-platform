//go:build integration

package service_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/corpus"
	"enterprise-rag-platform/backend/internal/lib/llm"
	"enterprise-rag-platform/backend/internal/lib/rerank"
	"enterprise-rag-platform/backend/internal/lib/telemetry"
	"enterprise-rag-platform/backend/internal/model"
	"enterprise-rag-platform/backend/internal/service"
)

type answer struct {
	meta      service.Meta
	text      string
	citations []model.Citation
	done      *service.Done
	failure   *service.Failure
}

func (r *rig) questions(p llm.Provider, change func(*config.Config)) *service.Questions {
	cfg := config.Default()
	if change != nil {
		change(&cfg)
	}
	return service.NewQuestions(r.db, r.retriever(r.index(cfg.Retrieval), cfg.Retrieval, rerank.Fake{}), p, &cfg, telemetry.NewMetrics(), time.Now)
}

func (r *rig) ask(q *service.Questions, u model.User, conversation uuid.UUID, text string) (a answer) {
	r.t.Helper()
	require.NoError(r.t, q.Ask(r.t.Context(), u, service.Question{Conversation: conversation, Text: text}, func(event any) error {
		switch e := event.(type) {
		case service.Meta:
			a.meta = e
		case service.Token:
			a.text += e.Text
		case model.Citation:
			a.citations = append(a.citations, e)
		case service.Done:
			a.done = &e
		case service.Failure:
			a.failure = &e
		}
		return nil
	}))
	return a
}

const lantern = "# Lantern rule\n\nThe lantern limit is 100 rupees per order."

func TestR2_InventedCitationsNeverReachTheReader(t *testing.T) {
	r := newRig(t)
	id := r.upload(lantern)
	r.drain(1)
	a := r.ask(r.questions(&llm.Fake{Reply: "The limit is 100 [S1] as said in [S7] and [S1, S9]."}, nil), r.user, uuid.Nil, "What is the lantern limit per order?")
	require.Equal(t, "The limit is 100 [S1] as said in  and [S1].", a.text)
	require.Len(t, a.citations, 1)
	require.Equal(t, id, a.citations[0].DocumentID)
	require.Equal(t, model.StatusAnswered, a.done.Status)
	require.Empty(t, a.done.Degraded)

	a = r.ask(r.questions(&llm.Fake{Reply: "It is 100."}, nil), r.user, uuid.Nil, "What is the lantern limit per order?")
	require.Equal(t, []string{service.DegradedCitations}, a.done.Degraded, "an answer without a source says so")
}

// A restricted document and a missing one must give the same reply.
func TestR7_NoEvidenceIsSaidTheSameWayForRestrictedAndMissing(t *testing.T) {
	r := newRig(t)
	r.upload(lantern) // confidential, for legal
	r.drain(1)
	agent := r.person("agent", 1, "support")
	calls := 0
	q := r.questions(&llm.Fake{Seen: func(llm.Request) { calls++ }}, nil)
	restricted, missing := r.ask(q, agent, uuid.Nil, "What is the lantern limit per order?"), r.ask(q, agent, uuid.Nil, "What is the volcano limit per order?")
	require.Equal(t, model.StatusNotFound, restricted.done.Status)
	restricted.meta, missing.meta = service.Meta{}, service.Meta{}
	require.Equal(t, missing, restricted)
	require.Zero(t, calls, "the model is not asked")

	a := r.ask(r.questions(&llm.Fake{Reply: "NOT_FOUND"}, nil), r.user, uuid.Nil, "What is the lantern limit per order?")
	require.Equal(t, restricted.text, a.text, "the model may also decide that the evidence has no answer")
	require.Equal(t, model.StatusNotFound, a.done.Status)
	require.Empty(t, a.citations)
}

func TestModelFailures(t *testing.T) {
	r := newRig(t)
	r.upload(lantern)
	r.drain(1)
	retryable, fatal := &llm.Error{Code: "x", Retryable: true}, &llm.Error{Code: "x"}
	calls := 0
	seen := func(llm.Request) { calls++ }
	for name, c := range map[string]struct {
		fake     *llm.Fake
		change   func(*config.Config)
		status   string
		degraded []string
		calls    int
	}{
		"retry works":    {fake: &llm.Fake{Err: retryable, Failures: 1}, status: model.StatusAnswered, degraded: []string{}, calls: 2},
		"retry fails":    {fake: &llm.Fake{Err: retryable}, status: model.StatusSourcesOnly, degraded: []string{service.DegradedModel}, calls: 2},
		"no retry":       {fake: &llm.Fake{Err: fatal}, status: model.StatusSourcesOnly, degraded: []string{service.DegradedModel}, calls: 1},
		"refusal":        {fake: &llm.Fake{Stop: llm.StopRefusal}, status: model.StatusSourcesOnly, degraded: []string{service.DegradedModel}, calls: 1},
		"too slow":       {fake: &llm.Fake{FirstToken: time.Minute}, change: func(c *config.Config) { c.LLM.FirstTokenLimit = 50 * time.Millisecond }, status: model.StatusSourcesOnly, degraded: []string{service.DegradedModel}, calls: 1},
		"output limit":   {fake: &llm.Fake{Reply: "It is 100 [S1]", Stop: llm.StopMaxTokens}, status: model.StatusAnswered, degraded: []string{service.DegradedTruncated}, calls: 1},
		"middle of text": {fake: &llm.Fake{Err: retryable, FailAfter: 3}, status: model.StatusIncomplete, calls: 1},
	} {
		t.Run(name, func(t *testing.T) {
			calls = 0
			c.fake.Seen = seen
			a := r.ask(r.questions(c.fake, c.change), r.user, uuid.Nil, "What is the lantern limit per order?")
			require.Equal(t, c.calls, calls)
			if c.status == model.StatusIncomplete {
				require.Nil(t, a.done)
				require.NotEmpty(t, a.text)
				require.True(t, a.failure.Retryable)
			} else {
				require.Equal(t, c.status, a.done.Status)
				require.Equal(t, c.degraded, a.done.Degraded)
				require.NotEmpty(t, a.citations)
			}
			var stored string
			require.NoError(t, r.owner.QueryRow(t.Context(), "SELECT status FROM messages WHERE id = $1", a.meta.MessageID).Scan(&stored))
			require.Equal(t, c.status, stored)
		})
	}
}

// external behaves like a model outside this system.
type external struct{ *llm.Fake }

func (external) External() bool { return true }

func TestConfidentialTextStaysInside(t *testing.T) {
	r := newRig(t)
	r.upload(lantern) // classification 2, the default limit is 1
	r.drain(1)
	calls := 0
	q := r.questions(external{&llm.Fake{Seen: func(llm.Request) { calls++ }}}, nil)
	a := r.ask(q, r.user, uuid.Nil, "What is the lantern limit per order?")
	require.Equal(t, model.StatusSourcesOnly, a.done.Status)
	require.Equal(t, []string{service.DegradedPolicy}, a.done.Degraded)
	require.Zero(t, calls)
	r.exec("UPDATE tenants SET external_llm_max_class = 2")
	a = r.ask(q, r.user, uuid.Nil, "What is the lantern limit per order?")
	require.Equal(t, model.StatusAnswered, a.done.Status)
	require.Equal(t, 1, r.count("SELECT count(*) FROM llm_usage WHERE cost_paise > 0"))
}

// An old answer can quote a document that the user has lost since. It must not come back through
// the prompt or the conversation.
func TestR1_HistoryIsCheckedAgain(t *testing.T) {
	r := newRig(t)
	r.upload(lantern)
	r.drain(1)
	lawyer := r.person("lawyer", 3, "legal")
	var prompts []string
	q := r.questions(&llm.Fake{Seen: func(req llm.Request) { prompts = append(prompts, fmt.Sprint(req)) }}, nil)
	first := r.ask(q, lawyer, uuid.Nil, "What is the lantern limit per order?")
	require.Contains(t, first.text, "100 rupees")
	c := first.meta.ConversationID

	next := r.ask(q, lawyer, c, "And how much is it?")
	require.Equal(t, model.StatusAnswered, next.done.Status, "the follow-up is understood")
	require.Len(t, prompts, 2)
	require.Contains(t, prompts[1], "{What is the lantern limit per order? ")

	r.exec("DELETE FROM group_members WHERE user_id = $1", lawyer.ID)
	res, err := r.docs.Create(t.Context(), r.user, "open", service.Upload{Title: "Open", Filename: "o.md", ACL: model.ACL{Principals: []string{"org:all"}}, Content: strings.NewReader("# Lantern colours\n\nThe lantern limit per order is printed in green.")})
	require.NoError(t, err)
	r.drain(1)
	after := r.ask(q, lawyer, c, "And how much is it?")
	require.Len(t, prompts, 3)
	require.NotContains(t, prompts[2], "100 rupees")
	require.NotContains(t, after.text, "100 rupees")
	for _, x := range after.citations {
		require.Equal(t, res.DocumentID, x.DocumentID)
	}

	page, err := q.Messages(t.Context(), lawyer, c, uuid.Max, 10)
	require.NoError(t, err)
	require.Len(t, page.Items, 3)
	require.NotContains(t, fmt.Sprint(page.Items), "100 rupees")
	require.False(t, page.Items[0].Withheld)
	require.True(t, page.Items[1].Withheld && page.Items[2].Withheld)

	_, err = q.Messages(t.Context(), r.user, c, uuid.Max, 10)
	require.Error(t, err, "conversations are private")
	require.Error(t, q.Feedback(t.Context(), r.user, first.meta.MessageID, 1, ""))
	require.NoError(t, q.Feedback(t.Context(), lawyer, first.meta.MessageID, -1, "x"))
	require.NoError(t, q.Feedback(t.Context(), lawyer, first.meta.MessageID, 1, "y"))
	require.Equal(t, 1, r.count("SELECT count(*) FROM feedback WHERE rating = 1"))
}

func TestReaderLeavesDuringAnswer(t *testing.T) {
	r := newRig(t)
	r.upload(lantern)
	r.drain(1)
	n := 0
	err := r.questions(&llm.Fake{}, nil).Ask(t.Context(), r.user, service.Question{Text: "What is the lantern limit per order?"}, func(any) error {
		if n++; n > 2 {
			return errors.New("gone")
		}
		return nil
	})
	require.NoError(t, err)
	require.Equal(t, 1, r.count("SELECT count(*) FROM messages WHERE status = 'incomplete'"))
}

// Measures the whole answer with the extractive fake model, and prints what the gate thresholds
// are fitted on.
func TestR2_R7_AnswerEvaluation(t *testing.T) {
	r := newRig(t)
	_, questions := r.corpus()
	q := r.questions(&llm.Fake{}, nil)
	users, err := (&service.Evaluator{DB: r.db, Tenant: r.tenant.ID}).Users(t.Context())
	require.NoError(t, err)
	type tally struct{ n, answered, correct, notFound, clarify int }
	byType := map[string]*tally{}
	scores := map[string][]float64{}
	for _, x := range questions {
		c := uuid.Nil
		if x.After != "" {
			c = r.ask(q, users[x.Persona], uuid.Nil, x.After).meta.ConversationID
		}
		a := r.ask(q, users[x.Persona], c, x.Text)
		if byType[x.Type] == nil {
			byType[x.Type] = &tally{}
		}
		k := byType[x.Type]
		k.n++
		switch a.done.Status {
		case model.StatusAnswered:
			k.answered++
			require.NotEmpty(t, a.citations, x.ID)
			if x.Answer != "" && strings.Contains(a.text, x.Answer) {
				k.correct++
			}
		case model.StatusNotFound:
			k.notFound++
		case model.StatusClarify:
			k.clarify++
		}
		if x.Type == corpus.Unanswerable || x.Type == corpus.Restricted {
			require.NotEqual(t, model.StatusAnswered, a.done.Status, x.ID)
		}
		var s float64
		require.NoError(t, r.owner.QueryRow(t.Context(), "SELECT (detail->>'confidence')::float8 FROM retrieval_traces WHERE id = $1", a.meta.MessageID).Scan(&s))
		scores[x.Type] = append(scores[x.Type], float64(int(s*100))/100)
	}
	require.Equal(t, byType[corpus.ExactCode].n, byType[corpus.ExactCode].correct)
	require.GreaterOrEqual(t, byType[corpus.Direct].correct, 38)
	for k, v := range byType {
		t.Logf("%-13s %+v confidence %v", k, *v, scores[k])
	}
}
