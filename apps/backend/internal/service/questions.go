package service

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/database"
	"enterprise-rag-platform/backend/internal/errs"
	"enterprise-rag-platform/backend/internal/lib/breaker"
	"enterprise-rag-platform/backend/internal/lib/cache"
	"enterprise-rag-platform/backend/internal/lib/guard"
	"enterprise-rag-platform/backend/internal/lib/llm"
	"enterprise-rag-platform/backend/internal/lib/rerank"
	"enterprise-rag-platform/backend/internal/lib/telemetry"
	"enterprise-rag-platform/backend/internal/model"
	"enterprise-rag-platform/backend/internal/repository"
	"enterprise-rag-platform/backend/internal/sqlerr"
)

const (
	historyTurns = 3
	rootSearch   = 10
	shownSources = 5
	excerptRunes = 240
	titleRunes   = 80
	saveTimeout  = 5 * time.Second
	// idleLimit is the longest silence allowed after the first piece of text.
	idleLimit = 20 * time.Second

	DegradedModel     = "llm"
	DegradedCap       = "cost_cap"
	DegradedPolicy    = "external_policy"
	DegradedCitations = "citations"
	DegradedTruncated = "truncated"
	DegradedHistory   = "history"

	// One text for every case without evidence, so that it never hints at restricted documents (R7).
	notFoundText = "I could not find an answer to this in the documents available to you."
	clarifyText  = "I found passages that may be related, but none that clearly answers this. Please add detail, such as the city, product or document you mean."
	sourcesText  = "I could not write an answer just now. These passages are the best matches."
)

// Events of one question, in order: meta, then token and citation, then done or error.
type (
	Meta struct {
		MessageID      uuid.UUID `json:"message_id"`
		ConversationID uuid.UUID `json:"conversation_id"`
		TraceID        string    `json:"trace_id"`
	}
	Token struct {
		Text string `json:"text"`
	}
	Usage struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	}
	Done struct {
		Status   string   `json:"status"`
		Degraded []string `json:"degraded"`
		Usage    Usage    `json:"usage"`
	}
	Failure struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		Retryable bool   `json:"retryable"`
	}
)

// Sink receives Meta, Token, model.Citation, Done and Failure values. An error means that the
// reader is gone.
type Sink func(event any) error

type Question struct {
	Conversation uuid.UUID // uuid.Nil starts a new conversation
	Text         string
}

type Questions struct {
	db        *database.Database
	retriever *Retriever
	provider  llm.Provider
	cfg       *config.Config
	metrics   *telemetry.Metrics
	breaker   *breaker.Breaker
	// Cache is optional.
	Cache *cache.Cache
}

func NewQuestions(db *database.Database, r *Retriever, p llm.Provider, cfg *config.Config, m *telemetry.Metrics, now func() time.Time) *Questions {
	return &Questions{db: db, retriever: r, provider: p, cfg: cfg, metrics: m, breaker: breaker.New(breakerFailures, breakerCooldown, now)}
}

// turn collects what will be stored.
type turn struct {
	model.Message
	sink    Sink
	gone    error // the reader disconnected
	usage   llm.Result
	called  bool
	detail  map[string]any
	failure *Failure
	text    strings.Builder
}

func (t *turn) emit(event any) error {
	if t.gone == nil {
		t.gone = t.sink(event)
	}
	return t.gone
}

func (t *turn) say(text string) {
	t.text.WriteString(text)
	_ = t.emit(Token{text})
}

func (t *turn) cite(s Source) {
	c := model.Citation{Marker: s.Name, DocumentID: s.DocumentID, Title: s.Title, Version: s.Version, Section: s.Heading, Page: s.PageFrom, Excerpt: excerpt(s.Text), UpdatedAt: s.UpdatedAt.UTC()}
	t.Citations = append(t.Citations, c)
	_ = t.emit(c)
}

func excerpt(s string) string {
	r := &guard.Redactor{}
	s = strings.Join(strings.Fields(r.Write(s)+r.Close()), " ")
	if runes := []rune(s); len(runes) > excerptRunes {
		return string(runes[:excerptRunes]) + "…"
	}
	return s
}

// Ask answers one question. An error means that nothing was sent; later problems are events.
func (s *Questions) Ask(ctx context.Context, u model.User, q Question, sink Sink) error {
	start := time.Now()
	text := strings.TrimSpace(q.Text)
	if n := len([]rune(text)); n == 0 || n > s.cfg.Limits.MaxQuestionRunes {
		return errs.BadRequest("INVALID_QUESTION", "The question is empty or too long")
	}
	history, root, err := s.history(ctx, u, q.Conversation)
	if err != nil {
		return err
	}
	conversation := q.Conversation
	if conversation == uuid.Nil {
		conversation = NewID()
	}
	t := &turn{sink: sink, detail: map[string]any{}, Message: model.Message{ID: NewID(), Question: text, Standalone: Standalone(text, root), Degraded: []string{}, Citations: []model.Citation{}, ContextDocuments: []uuid.UUID{}}}
	traceID := telemetry.TraceID(ctx)
	if err := t.emit(Meta{t.ID, conversation, traceID}); err != nil {
		return err
	}

	if err := s.answer(ctx, u, t, history); err != nil && ctx.Err() == nil && t.gone == nil {
		zerolog.Ctx(ctx).Error().Str("cause", sqlerr.Safe(err)).Msg("question failed")
		s.metrics.Questions.WithLabelValues("error").Inc()
		_ = t.emit(Failure{"UNAVAILABLE", "The question could not be answered. Please try again.", true})
		return nil
	}
	if (ctx.Err() != nil || t.gone != nil) && (t.Status == "" || t.failure != nil) {
		t.Status = model.StatusIncomplete
	}
	t.Answer = t.text.String()
	s.metrics.Questions.WithLabelValues(t.Status).Inc()
	s.metrics.StageDuration.WithLabelValues("total").Observe(time.Since(start).Seconds())
	if err := s.save(ctx, u, conversation, traceID, t); err != nil {
		zerolog.Ctx(ctx).Error().Str("cause", sqlerr.Safe(err)).Msg("answer was not stored")
		t.Degraded = append(t.Degraded, DegradedHistory)
	}
	if t.failure != nil {
		_ = t.emit(*t.failure)
		return nil
	}
	_ = t.emit(Done{t.Status, t.Degraded, Usage{t.usage.InputTokens, t.usage.OutputTokens}})
	return nil
}

// history returns earlier turns that the user may still read, oldest first, and the last question
// that stood on its own. Earlier answers can quote documents that the user has lost since.
func (s *Questions) history(ctx context.Context, u model.User, conversation uuid.UUID) (turns []model.Message, root string, err error) {
	if conversation == uuid.Nil {
		return nil, "", nil
	}
	err = s.db.InTenant(ctx, u.TenantID, func(tx pgx.Tx) error {
		ok, err := repository.OwnsConversation(ctx, tx, u, conversation)
		if err != nil {
			return err
		}
		if !ok {
			return errs.NotFound()
		}
		recent, err := repository.Messages(ctx, tx, u, conversation, uuid.Max, rootSearch)
		if err != nil {
			return err
		}
		for _, m := range recent {
			if m.Question == m.Standalone {
				root = m.Question
				break
			}
		}
		if err := withhold(ctx, tx, u, recent); err != nil {
			return err
		}
		for _, m := range recent {
			if len(turns) < historyTurns && !m.Withheld && m.Status == model.StatusAnswered {
				turns = append([]model.Message{m}, turns...)
			}
		}
		return nil
	})
	return turns, root, err
}

// withhold removes answers that rest on a document the user may not read now.
func withhold(ctx context.Context, tx pgx.Tx, u model.User, messages []model.Message) error {
	var ids []uuid.UUID
	for _, m := range messages {
		ids = append(ids, m.ContextDocuments...)
	}
	if len(ids) == 0 {
		return nil
	}
	ok, err := repository.StillReadable(ctx, tx, u, ids)
	if err != nil {
		return err
	}
	for i := range messages {
		for _, id := range messages[i].ContextDocuments {
			if !ok[id] {
				messages[i].Withheld, messages[i].Answer, messages[i].Citations = true, "", []model.Citation{}
				break
			}
		}
	}
	return nil
}

func (s *Questions) degrade(t *turn, component string) {
	t.Degraded = append(t.Degraded, component)
	s.metrics.Degraded.WithLabelValues(component).Inc()
}

func (s *Questions) answer(ctx context.Context, u model.User, t *turn, history []model.Message) error {
	key := ""
	if len(history) == 0 && t.Standalone == t.Question { // Follow-ups depend on more than the question.
		var hit bool
		var err error
		if key, hit, err = s.cached(ctx, u, t); err != nil || hit {
			return err
		}
	}
	found, err := s.retriever.Retrieve(ctx, u, t.Standalone, SearchOptions{})
	if err != nil {
		return err
	}
	t.detail = found.Explain()
	t.Degraded = append(t.Degraded, found.Degraded...)
	score, low, high := s.confidence(ctx, t.Standalone, found)
	t.detail["confidence"], t.detail["prompt_version"] = score, promptVersion
	sources := selectContext(found.Passages, s.cfg.Retrieval)
	if score < low {
		sources = nil
	}
	sources, history, limit, err := s.authorise(ctx, u, sources, history)
	if err != nil {
		return err
	}
	if len(sources) == 0 {
		t.Status = model.StatusNotFound
		t.say(notFoundText)
		return nil
	}
	for _, src := range sources {
		t.ContextDocuments = append(t.ContextDocuments, src.DocumentID)
	}
	if score < high {
		s.sourcesOnly(t, sources, model.StatusClarify, clarifyText)
		return nil
	}
	if s.provider.External() {
		for _, src := range sources {
			if src.Classification > limit {
				s.degrade(t, DegradedPolicy)
				s.sourcesOnly(t, sources, model.StatusSourcesOnly, sourcesText)
				return nil
			}
		}
		// Earlier answers may quote passages above the limit, so they stay here.
		history = nil
	}
	for _, m := range history {
		t.ContextDocuments = append(t.ContextDocuments, m.ContextDocuments...)
	}
	if err := s.generate(ctx, t, sources, history); err != nil {
		return err
	}
	s.remember(ctx, u, t, key, sources)
	return nil
}

type cachedAnswer struct {
	Answer    string           `json:"answer"`
	Citations []model.Citation `json:"citations"`
	Chunks    []string         `json:"chunks"`
}

// cached serves a stored answer if every passage behind it is still current and readable by this
// user. That check, and not the removal of cache entries, is what makes it safe (R1, R3, R4).
func (s *Questions) cached(ctx context.Context, u model.User, t *turn) (key string, hit bool, err error) {
	if s.Cache == nil || s.cfg.Retrieval.AnswerCacheTTL <= 0 {
		return "", false, nil
	}
	if err := s.db.InTenant(ctx, u.TenantID, func(tx pgx.Tx) error {
		sets, err := repository.ReadableACLSets(ctx, tx, u)
		if err != nil {
			return err
		}
		slices.Sort(sets)
		g, err := repository.ActiveGeneration(ctx, tx)
		if err != nil {
			return err
		}
		key, err = cache.Key("answer", u.TenantID, sets, u.Clearance, g.ID, promptVersion, s.provider.Model(), t.Question)
		return err
	}); err != nil {
		return "", false, err
	}
	var a cachedAnswer
	if data, ok := s.Cache.Get(ctx, key); ok && json.Unmarshal(data, &a) != nil {
		a.Chunks = nil // An unreadable entry is a miss.
	}
	if len(a.Chunks) == 0 {
		s.metrics.Cache.WithLabelValues("answer", "miss").Inc()
		return key, false, nil
	}
	var passages map[string]repository.Passage
	if err := s.db.InTenant(ctx, u.TenantID, func(tx pgx.Tx) (err error) {
		passages, err = repository.LoadPassages(ctx, tx, u, a.Chunks)
		return err
	}); err != nil {
		return "", false, err
	}
	documents := []uuid.UUID{}
	for _, id := range a.Chunks {
		p, ok := passages[id]
		if !ok || !p.Current {
			s.metrics.Cache.WithLabelValues("answer", "refused").Inc()
			return key, false, nil
		}
		documents = append(documents, p.DocumentID)
	}
	s.metrics.Cache.WithLabelValues("answer", "hit").Inc()
	t.Status, t.ContextDocuments, t.detail = model.StatusAnswered, documents, map[string]any{"cache": "hit"}
	t.say(a.Answer)
	for _, c := range a.Citations {
		t.Citations = append(t.Citations, c)
		_ = t.emit(c)
	}
	return key, true, nil
}

// remember stores only complete answers with sources.
func (s *Questions) remember(ctx context.Context, u model.User, t *turn, key string, sources []Source) {
	if key == "" || t.Status != model.StatusAnswered || len(t.Degraded) > 0 || t.gone != nil {
		return
	}
	a := cachedAnswer{Answer: t.text.String(), Citations: t.Citations}
	for _, src := range sources {
		a.Chunks = append(a.Chunks, src.ChunkID)
	}
	if data, err := json.Marshal(a); err == nil {
		s.Cache.Set(ctx, key, data, s.cfg.Retrieval.AnswerCacheTTL, u.TenantID, t.ContextDocuments...)
	}
}

func (s *Questions) sourcesOnly(t *turn, sources []Source, status, text string) {
	t.Status = status
	t.say(text)
	for _, src := range sources[:min(shownSources, len(sources))] {
		t.cite(src)
	}
}

// confidence is not the fused rank score, which says nothing about quality. Without a reranker it
// is the weighted share of the question's words that the best passage contains.
func (s *Questions) confidence(ctx context.Context, question string, found Retrieved) (score, low, high float64) {
	r := s.cfg.Retrieval
	if found.Reranked && s.cfg.Rerank.Provider == "tei" {
		return found.Passages[0].Rerank, r.CrossLow, r.CrossHigh
	}
	texts := make([]string, len(found.Passages))
	for i, p := range found.Passages {
		texts[i] = p.Title + "\n" + p.Heading + "\n" + p.Text
	}
	scores, err := rerank.Fake{}.Rerank(ctx, question, texts)
	if err != nil {
		return 0, r.CoverageLow, r.CoverageHigh
	}
	for _, v := range scores {
		score = max(score, v)
	}
	return score, r.CoverageLow, r.CoverageHigh
}

// authorise is check 3, just before the prompt. It drops passages and earlier turns that the user
// may no longer read.
func (s *Questions) authorise(ctx context.Context, u model.User, sources []Source, history []model.Message) (keep []Source, turns []model.Message, limit int16, err error) {
	limit = int16(s.cfg.LLM.ExternalMaxClass) // #nosec G115 -- validated to be 0 to 3
	if len(sources) == 0 {
		return nil, nil, limit, nil
	}
	err = s.db.InTenant(ctx, u.TenantID, func(tx pgx.Tx) error {
		ids := make([]string, len(sources))
		for i, src := range sources {
			ids[i] = src.ChunkID
		}
		now, err := repository.LoadPassages(ctx, tx, u, ids)
		if err != nil {
			return err
		}
		for _, src := range sources {
			if p, ok := now[src.ChunkID]; ok {
				src.Passage = p
				keep = append(keep, src)
			}
		}
		if err := withhold(ctx, tx, u, history); err != nil {
			return err
		}
		for _, m := range history {
			if !m.Withheld {
				turns = append(turns, m)
			}
		}
		own, err := repository.ExternalLimit(ctx, tx, u.TenantID)
		if own != nil {
			limit = *own
		}
		return err
	})
	s.metrics.AccessDropped.WithLabelValues("prompt").Add(float64(len(sources) - len(keep)))
	return keep, turns, limit, err
}

var (
	errFirstToken = errors.New("the model did not start in time")
	errIdle       = errors.New("the model stopped sending")
	errSwallow    = errors.New("the model found no answer")
)

// generate streams the answer through the filters. Text leaves only after them.
func (s *Questions) generate(ctx context.Context, t *turn, sources []Source, history []model.Message) error {
	prompt, err := buildPrompt(t.Standalone, sources)
	if err != nil {
		return err
	}
	req := llm.Request{System: instructions, Prompt: prompt, MaxTokens: s.cfg.LLM.MaxOutputTokens}
	for _, m := range history {
		req.History = append(req.History, llm.Turn{Question: m.Question, Answer: stripMarkers(m.Answer)})
	}
	byName, known := map[string]Source{}, map[string]bool{}
	for _, src := range sources {
		byName[src.Name], known[src.Name] = src, true
	}
	cites := &citationFilter{known: known}
	redact := &guard.Redactor{}
	release := func(text string) {
		if text != "" {
			t.say(text)
		}
	}
	shown := 0
	pass := func(text string) error {
		release(redact.Write(cites.Write(text)))
		for ; shown < len(cites.Used); shown++ {
			t.cite(byName[cites.Used[shown]])
		}
		return t.gone
	}
	head, decided, notFound := "", false, false
	onText := func(text string) error {
		if decided {
			return pass(text)
		}
		head += text
		trimmed := strings.TrimSpace(head)
		if strings.HasPrefix(trimmed, llm.NotFound) {
			notFound = true
			return errSwallow
		}
		if strings.HasPrefix(llm.NotFound, trimmed) {
			return nil
		}
		decided = true
		return pass(head)
	}

	start := time.Now()
	res, callErr := s.call(ctx, req, func(text string) error {
		if !t.called {
			t.called = true
			s.metrics.StageDuration.WithLabelValues("first_token").Observe(time.Since(start).Seconds())
		}
		return onText(text)
	}, func() bool { return !t.called })
	s.metrics.StageDuration.WithLabelValues("generate").Observe(time.Since(start).Seconds())
	t.usage = res
	s.metrics.LLMTokens.WithLabelValues("input").Add(float64(res.InputTokens))
	s.metrics.LLMTokens.WithLabelValues("output").Add(float64(res.OutputTokens))
	if notFound {
		t.Status, t.ContextDocuments = model.StatusNotFound, []uuid.UUID{}
		t.say(notFoundText)
		return nil
	}
	if callErr == nil && !decided && head != "" {
		decided = true
		_ = pass(head)
	}
	release(redact.Write(cites.Close()) + redact.Close())
	s.metrics.InventedCitations.Add(float64(cites.Invented))
	s.metrics.OutputBlocked.Add(float64(redact.Removed))
	t.detail["invented_citations"] = cites.Invented
	if ctx.Err() != nil || t.gone != nil {
		t.Status = model.StatusIncomplete
		return nil //nolint:nilerr // the reader left, which the status records
	}

	refused := callErr == nil && res.Stop == llm.StopRefusal
	switch {
	case strings.TrimSpace(t.text.String()) == "":
		if errors.Is(callErr, llm.ErrCap) {
			s.degrade(t, DegradedCap)
		} else {
			s.degrade(t, DegradedModel)
		}
		s.sourcesOnly(t, sources, model.StatusSourcesOnly, sourcesText)
	case callErr != nil || refused:
		t.Status = model.StatusIncomplete
		t.failure = &Failure{"MODEL_INTERRUPTED", "The answer stopped early and is incomplete.", !refused}
	default:
		t.Status = model.StatusAnswered
		if res.Stop == llm.StopMaxTokens {
			s.degrade(t, DegradedTruncated)
		}
		if len(cites.Used) == 0 { // The reader must know that no source supports this text.
			s.degrade(t, DegradedCitations)
		}
	}
	return nil
}

// call runs the model with time limits, and tries once more if it failed before any text.
func (s *Questions) call(ctx context.Context, req llm.Request, onText func(string) error, silent func() bool) (res llm.Result, err error) {
	for attempt := range 2 {
		if err = s.breaker.Allow(); err != nil {
			return res, err
		}
		limited, cancel := context.WithCancelCause(ctx)
		timer := time.AfterFunc(s.cfg.LLM.FirstTokenLimit, func() {
			if silent() {
				cancel(errFirstToken)
			} else {
				cancel(errIdle)
			}
		})
		var stopped error
		res, err = s.provider.Stream(limited, req, func(text string) error {
			timer.Reset(idleLimit)
			stopped = onText(text)
			return stopped
		})
		timer.Stop()
		if err != nil && ctx.Err() == nil && limited.Err() != nil {
			err = context.Cause(limited)
		}
		cancel(nil)
		// Our own decision to stop, or an empty budget, is not a fault of the model.
		if stopped != nil || errors.Is(err, llm.ErrCap) {
			s.breaker.Record(nil)
			return res, err
		}
		s.breaker.Record(err)
		var known *llm.Error
		if err == nil || ctx.Err() != nil || attempt == 1 || !silent() || !errors.As(err, &known) || !known.Retryable {
			break
		}
	}
	if err != nil && ctx.Err() == nil {
		zerolog.Ctx(ctx).Warn().Str("component", "llm").Str("cause", err.Error()).Msg("model call failed")
	}
	return res, err
}

// stripMarkers removes citations from earlier answers, because S1 means something else now.
func stripMarkers(s string) string {
	f := &citationFilter{}
	return f.Write(s) + f.Close()
}

func (s *Questions) save(ctx context.Context, u model.User, conversation uuid.UUID, traceID string, t *turn) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), saveTimeout)
	defer cancel()
	title := []rune(t.Question)
	return s.db.InTenant(ctx, u.TenantID, func(tx pgx.Tx) error {
		if err := repository.SaveMessage(ctx, tx, u, conversation, string(title[:min(titleRunes, len(title))]), t.Message, traceID); err != nil {
			return err
		}
		if err := repository.SaveTrace(ctx, tx, u, t.ID, traceID, t.detail); err != nil {
			return err
		}
		if t.usage.InputTokens+t.usage.OutputTokens == 0 {
			return nil
		}
		var paise int64
		if s.provider.External() {
			paise = llm.CostPaise(s.cfg.LLM, int64(t.usage.InputTokens), int64(t.usage.OutputTokens))
			s.metrics.LLMCostPaise.Add(float64(paise))
		}
		return repository.SaveUsage(ctx, tx, u, t.ID, s.provider.Model(), t.usage.InputTokens, t.usage.OutputTokens, paise)
	})
}

func (s *Questions) Conversations(ctx context.Context, u model.User, before uuid.UUID, limit int) (page model.Page[model.Conversation], err error) {
	err = s.db.InTenant(ctx, u.TenantID, func(tx pgx.Tx) (err error) {
		page.Items, err = repository.Conversations(ctx, tx, u, before, limit+1)
		return err
	})
	paginate(&page, limit, func(c model.Conversation) uuid.UUID { return c.ID })
	return page, err
}

// Messages lists a conversation, newest first. Answers whose sources the user has lost are withheld.
func (s *Questions) Messages(ctx context.Context, u model.User, conversation, before uuid.UUID, limit int) (page model.Page[model.Message], err error) {
	err = s.db.InTenant(ctx, u.TenantID, func(tx pgx.Tx) error {
		ok, err := repository.OwnsConversation(ctx, tx, u, conversation)
		if err != nil {
			return err
		}
		if !ok {
			return errs.NotFound()
		}
		if page.Items, err = repository.Messages(ctx, tx, u, conversation, before, limit+1); err != nil {
			return err
		}
		return withhold(ctx, tx, u, page.Items)
	})
	paginate(&page, limit, func(m model.Message) uuid.UUID { return m.ID })
	return page, err
}

func (s *Questions) Feedback(ctx context.Context, u model.User, message uuid.UUID, rating int16, comment string) error {
	return s.db.InTenant(ctx, u.TenantID, func(tx pgx.Tx) error {
		ok, err := repository.SaveFeedback(ctx, tx, u, message, rating, comment)
		if err == nil && !ok {
			return errs.NotFound()
		}
		return err
	})
}
