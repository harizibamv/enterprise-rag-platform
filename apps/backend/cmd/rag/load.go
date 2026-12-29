package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/database"
	"enterprise-rag-platform/backend/internal/lib/auth"
	domain "enterprise-rag-platform/backend/internal/model"
	"enterprise-rag-platform/backend/internal/server"
	"enterprise-rag-platform/backend/internal/service"
)

// The synthetic load: teams own documents, and people belong to few or many teams. Half of the
// people read few chunks and get exact search. The others read many and get HNSW.
const (
	loadTeams    = 60
	loadPeople   = 200
	loadSections = 40
	loadWords    = 110
	vocabulary   = 30_000
)

type loadOptions struct {
	Documents int
	PerMinute int // 0 uploads as fast as possible
	Rate      int
	Duration  time.Duration
	API       string
	Metrics   string
}

func loadText(document int) (text string, sections [][]string) {
	r := rand.New(rand.NewPCG(uint64(document), 7)) // #nosec G115 G404 -- repeatable test data
	zipf := rand.NewZipf(r, 1.07, 8, vocabulary-1)
	var b strings.Builder
	for s := range loadSections {
		words := make([]string, loadWords)
		for i := range words {
			words[i] = loadWord(zipf.Uint64())
		}
		sections = append(sections, words)
		fmt.Fprintf(&b, "## %s %s\n\n", words[0], words[1])
		for i := 0; i < len(words); i += 11 {
			b.WriteString(strings.Join(words[i:min(i+11, len(words))], " ") + ". ")
		}
		if s < loadSections-1 {
			b.WriteString("\n\n")
		}
	}
	return b.String(), sections
}

// loadWord spells a number in syllables, so that stemming and the tokenizer see normal words.
func loadWord(n uint64) string {
	const consonants, vowels = "bdfgklmnprstvz", "aeiou"
	n += 70
	var b strings.Builder
	for ; n > 0; n /= 70 {
		b.WriteByte(consonants[n%70/5])
		b.WriteByte(vowels[n%5])
	}
	return b.String()
}

// load fills the index through the normal pipeline, or asks questions at a fixed rate.
func load(ctx context.Context, cfg *config.Config, action string, opt loadOptions, out io.Writer) error {
	if cfg.Env == "production" {
		return errors.New("the load generator must not run in production")
	}
	switch action {
	case "fill":
		return loadFill(ctx, cfg, opt, out)
	case "ask":
		return loadAsk(ctx, cfg, opt, out)
	}
	return errors.New("usage: rag load --action=fill --documents=N [--per-minute=N] | --action=ask --rate=N --duration=D")
}

func loadFill(ctx context.Context, cfg *config.Config, opt loadOptions, out io.Writer) error {
	conn, err := database.OwnerConn(ctx, cfg.Database)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	admin := domain.User{Role: "admin", Clearance: 3}
	if err := pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT t.id, u.id FROM tenants t JOIN users u ON u.tenant_id = t.id AND u.subject = 'admin' WHERE t.external_id = $1", demoTenant).Scan(&admin.TenantID, &admin.ID); err != nil {
			return fmt.Errorf("the demo company is missing, run seed first: %w", err)
		}
		for g := range loadTeams {
			admin.Groups = append(admin.Groups, fmt.Sprintf("team-%02d", g))
		}
		member := func(user uuid.UUID, groups []string) error {
			_, err := tx.Exec(ctx, "INSERT INTO group_members SELECT $1, g, $2 FROM unnest($3::text[]) g ON CONFLICT DO NOTHING", admin.TenantID, user, groups)
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO groups SELECT $1, g FROM unnest($2::text[]) g ON CONFLICT DO NOTHING", admin.TenantID, admin.Groups); err != nil {
			return err
		}
		if err := member(admin.ID, admin.Groups); err != nil {
			return err
		}
		for p := range loadPeople {
			var id uuid.UUID
			if err := tx.QueryRow(ctx, `INSERT INTO users (tenant_id, id, subject, clearance) VALUES ($1, $2, $3, 1)
				ON CONFLICT (tenant_id, subject) DO UPDATE SET clearance = 1 RETURNING id`, admin.TenantID, service.NewID(), loadPerson(p)).Scan(&id); err != nil {
				return err
			}
			if err := member(id, loadGroups(p)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	stores, err := server.OpenStores(ctx, cfg)
	if err != nil {
		return err
	}
	defer func() { _ = stores.Close(context.WithoutCancel(ctx)) }()
	docs := service.NewDocuments(stores.DB, stores.Blobs)
	run := service.NewID().String()
	var first int
	count := func(q string) (n int, err error) { return n, conn.QueryRow(ctx, q, admin.TenantID).Scan(&n) }
	if first, err = count("SELECT count(*) FROM documents WHERE tenant_id = $1 AND title LIKE 'Load %'"); err != nil {
		return err
	}
	const indexed = "SELECT count(*) FROM documents WHERE tenant_id = $1 AND title LIKE 'Load %' AND active_version IS NOT NULL"
	start := time.Now()
	var pace <-chan time.Time
	if opt.PerMinute > 0 {
		tick := time.NewTicker(time.Minute / time.Duration(opt.PerMinute))
		defer tick.Stop()
		pace = tick.C
	}
	var wg sync.WaitGroup
	var failed atomic.Pointer[error]
	slots := make(chan struct{}, 8)
	for i := first; i < first+opt.Documents && failed.Load() == nil && ctx.Err() == nil; i++ {
		if pace != nil {
			<-pace
		}
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			text, _ := loadText(i)
			acl := domain.ACL{Principals: []string{"grp:" + loadTeam(i)}, Classification: 1}
			if i%20 == 0 {
				acl.Principals = []string{"org:all"}
			}
			if _, err := docs.Create(ctx, admin, fmt.Sprintf("%s-%d", run, i), service.Upload{Title: fmt.Sprintf("Load %d", i), Filename: "load.md", ACL: acl, Content: strings.NewReader(text)}); err != nil {
				failed.Store(&err)
			}
		})
	}
	wg.Wait()
	if err := failed.Load(); err != nil {
		return *err
	}
	uploaded := time.Since(start)
	for last := time.Now(); ; {
		n, err := count(indexed)
		if err != nil {
			return err
		}
		if n >= first+opt.Documents {
			break
		}
		if time.Since(last) > 15*time.Second {
			last = time.Now()
			_, _ = fmt.Fprintf(out, "%s: %d of %d indexed\n", time.Since(start).Round(time.Second), n-first, opt.Documents)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	total := time.Since(start)
	chunks, err := count("SELECT count(*) FROM search_entries WHERE tenant_id = $1")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "%d documents uploaded in %.1f s and searchable after %.1f s: %.0f documents per minute. The index now holds %d entries.\n",
		opt.Documents, uploaded.Seconds(), total.Seconds(), float64(opt.Documents)/total.Minutes(), chunks)
	return err
}

func loadPerson(p int) string { return fmt.Sprintf("load-%03d", p) }

func loadTeam(document int) string { return fmt.Sprintf("team-%02d", document%loadTeams) }

func loadGroups(p int) (groups []string) {
	n := 1 + p%3
	if p%2 == 1 {
		n = 20 + p%20
	}
	for i := range n {
		groups = append(groups, fmt.Sprintf("team-%02d", (p*7+i)%loadTeams))
	}
	return groups
}

type loadResult struct {
	status       string
	first, total time.Duration
}

// loadAsk is an open loop: questions start on time even when earlier ones are slow.
func loadAsk(ctx context.Context, cfg *config.Config, opt loadOptions, out io.Writer) error {
	if opt.Rate < 1 || opt.Duration <= 0 {
		return errors.New("--rate and --duration are required")
	}
	stores, err := server.OpenStores(ctx, cfg)
	if err != nil {
		return err
	}
	var documents int
	err = stores.DB.InSystem(ctx, func(tx pgx.Tx) error {
		var tenant uuid.UUID
		if err := tx.QueryRow(ctx, "SELECT id FROM tenants WHERE external_id = $1", demoTenant).Scan(&tenant); err != nil {
			return err
		}
		return stores.DB.InTenant(ctx, tenant, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, "SELECT count(*) FROM documents WHERE title LIKE 'Load %' AND active_version IS NOT NULL").Scan(&documents)
		})
	})
	_ = stores.Close(ctx)
	if err != nil {
		return err
	}
	if documents == 0 {
		return errors.New("no load documents, run --action=fill first")
	}
	issuer, err := auth.NewLocal(cfg.Env, cfg.Auth.LocalSecret, 24*time.Hour, time.Now)
	if err != nil {
		return err
	}
	tokens := make([]string, loadPeople)
	for p := range tokens {
		if tokens[p], err = issuer.Issue(auth.Identity{Organisation: demoTenant, Subject: loadPerson(p)}); err != nil {
			return err
		}
	}
	before, err := scrape(ctx, opt.Metrics)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 512}}
	total := int(opt.Duration.Seconds()) * opt.Rate
	results := make([]loadResult, total)
	var wg sync.WaitGroup
	var inFlight, peak atomic.Int64
	late := time.Duration(0)
	seed := rand.Uint64() // #nosec G404 -- another run must not repeat questions, or it would measure the cache
	start := time.Now()
	for i := range total {
		due := start.Add(time.Duration(i) * time.Second / time.Duration(opt.Rate))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Until(due)):
		}
		late = max(late, time.Since(due))
		wg.Go(func() {
			peak.Store(max(peak.Load(), inFlight.Add(1)))
			defer inFlight.Add(-1)
			r := rand.New(rand.NewPCG(seed, uint64(i))) // #nosec G115 G404
			person := r.IntN(loadPeople)
			results[i] = askOnce(ctx, client, opt.API, tokens[person], loadQuestion(r, person, documents))
		})
	}
	wg.Wait()
	took := time.Since(start)
	after, err := scrape(ctx, opt.Metrics)
	if err != nil {
		return err
	}
	statuses := map[string]int{}
	var first, all []time.Duration
	for _, r := range results {
		statuses[r.status]++
		if r.first > 0 {
			first = append(first, r.first)
			all = append(all, r.total)
		}
	}
	_, _ = fmt.Fprintf(out, "%d questions in %.0f s (%.1f/s wanted %d/s), %d documents, up to %d at once, latest start %.0f ms late.\nOutcomes: %v\n\n",
		total, took.Seconds(), float64(total)/took.Seconds(), opt.Rate, documents, peak.Load(), ms(late), statuses)
	_, _ = fmt.Fprintln(out, "| Measured by the client | p50 ms | p95 ms | p99 ms | max ms |\n|---|---|---|---|---|")
	for _, row := range []struct {
		name  string
		times []time.Duration
	}{{"first text", first}, {"whole answer", all}} {
		slices.Sort(row.times)
		at := func(q float64) float64 {
			if len(row.times) == 0 {
				return math.NaN()
			}
			return ms(row.times[int(q*float64(len(row.times)-1))])
		}
		_, _ = fmt.Fprintf(out, "| %s | %.0f | %.0f | %.0f | %.0f |\n", row.name, at(.5), at(.95), at(.99), at(1))
	}
	_, _ = fmt.Fprint(out, "\nFirst text p95 in each tenth of the run, ms:")
	for part := range 10 {
		var times []time.Duration
		for _, r := range results[part*total/10 : (part+1)*total/10] {
			if r.first > 0 {
				times = append(times, r.first)
			}
		}
		slices.Sort(times)
		if len(times) > 0 {
			_, _ = fmt.Fprintf(out, " %.0f", ms(times[int(.95*float64(len(times)-1))]))
		}
	}
	_, _ = fmt.Fprintln(out)
	_, _ = fmt.Fprintln(out, "\n| Stage, from the server's histogram | count | mean ms | p50 ms | p95 ms | p99 ms |\n|---|---|---|---|---|---|")
	stages := before.stages(after)
	for _, name := range slices.Sorted(maps(stages)) {
		h := stages[name]
		_, _ = fmt.Fprintf(out, "| %s | %d | %.1f | %.0f | %.0f | %.0f |\n", name, h.count, 1000*h.sum/float64(h.count), 1000*h.quantile(.5), 1000*h.quantile(.95), 1000*h.quantile(.99))
	}
	_, _ = fmt.Fprintln(out, "\nCounters that changed:")
	for _, name := range []string{"rag_vector_plan_total", "rag_vector_shortfall_total", "rag_cache_total", "rag_degraded_total", "rag_rate_limited_total", "rag_access_dropped_total"} {
		for _, line := range before.counters(after, name) {
			_, _ = fmt.Fprintln(out, "-", line)
		}
	}
	return nil
}

func maps[V any](m map[string]V) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

// loadQuestion takes words from one section of a document. Four of five questions are about a
// document that the person may read. Fewer than that would rarely reach the model.
func loadQuestion(r *rand.Rand, person, documents int) string {
	document := r.IntN(documents)
	groups := loadGroups(person)
	for own := r.IntN(5) > 0; own && !slices.Contains(groups, loadTeam(document)); {
		document = r.IntN(documents)
	}
	_, sections := loadText(document)
	words := slices.Clone(sections[r.IntN(len(sections))])
	r.Shuffle(len(words), func(i, j int) { words[i], words[j] = words[j], words[i] })
	return "What is known about " + strings.Join(words[:6], " ") + "?"
}

func askOnce(ctx context.Context, client *http.Client, api, token, question string) (res loadResult) {
	body, err := json.Marshal(map[string]string{"question": question})
	if err != nil {
		return loadResult{status: "client error"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, api+"/api/v1/questions", bytes.NewReader(body))
	if err != nil {
		return loadResult{status: "client error"}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	reply, err := client.Do(req)
	if err != nil {
		return loadResult{status: "connection failed"}
	}
	defer func() { _ = reply.Body.Close() }()
	if reply.StatusCode != http.StatusOK {
		return loadResult{status: fmt.Sprintf("HTTP %d", reply.StatusCode)}
	}
	res.status = "cut off"
	lines := bufio.NewScanner(reply.Body)
	event := ""
	for lines.Scan() {
		line := lines.Text()
		if name, ok := strings.CutPrefix(line, "event: "); ok {
			event = name
			if event == "token" && res.first == 0 {
				res.first = time.Since(start)
			}
		}
		if data, ok := strings.CutPrefix(line, "data: "); ok && (event == "done" || event == "error") {
			var done service.Done
			res.status = event
			if json.Unmarshal([]byte(data), &done) == nil && done.Status != "" {
				res.status = done.Status
			}
		}
	}
	res.total = time.Since(start)
	return res
}

type samples map[string]*dto.MetricFamily

func scrape(ctx context.Context, url string) (samples, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req) // #nosec G704 -- the operator gives the address
	if err != nil {
		return nil, fmt.Errorf("read metrics: %w", err)
	}
	defer func() { _ = res.Body.Close() }()
	parser := expfmt.NewTextParser(model.UTF8Validation)
	return parser.TextToMetricFamilies(res.Body)
}

func labels(m *dto.Metric) string {
	var out []string
	for _, l := range m.GetLabel() {
		out = append(out, l.GetName()+"="+l.GetValue())
	}
	return strings.Join(out, ",")
}

func (s samples) counters(after samples, name string) (lines []string) {
	old := map[string]float64{}
	for _, m := range s[name].GetMetric() {
		old[labels(m)] = m.GetCounter().GetValue()
	}
	for _, m := range after[name].GetMetric() {
		if d := m.GetCounter().GetValue() - old[labels(m)]; d > 0 {
			lines = append(lines, fmt.Sprintf("%s{%s}: %.0f", name, labels(m), d))
		}
	}
	return lines
}

type histogram struct {
	count  uint64
	sum    float64
	bounds []float64
	upTo   []uint64
}

func (s samples) stages(after samples) map[string]histogram {
	const name = "rag_question_stage_seconds"
	old := map[string]*dto.Histogram{}
	for _, m := range s[name].GetMetric() {
		old[labels(m)] = m.GetHistogram()
	}
	out := map[string]histogram{}
	for _, m := range after[name].GetMetric() {
		h, o := m.GetHistogram(), old[labels(m)]
		d := histogram{count: h.GetSampleCount() - o.GetSampleCount(), sum: h.GetSampleSum() - o.GetSampleSum()}
		for i, b := range h.GetBucket() {
			n := b.GetCumulativeCount()
			if o != nil {
				n -= o.GetBucket()[i].GetCumulativeCount()
			}
			d.bounds, d.upTo = append(d.bounds, b.GetUpperBound()), append(d.upTo, n)
		}
		if d.count > 0 {
			out[strings.TrimPrefix(labels(m), "stage=")] = d
		}
	}
	return out
}

// quantile interpolates inside a bucket, as Prometheus does.
func (h histogram) quantile(q float64) float64 {
	rank := q * float64(h.count)
	low, below := 0.0, 0.0
	for i, bound := range h.bounds {
		if n := float64(h.upTo[i]); n >= rank {
			if math.IsInf(bound, 1) {
				return low
			}
			if n == below {
				return bound
			}
			return low + (bound-low)*(rank-below)/(n-below)
		}
		low, below = bound, float64(h.upTo[i])
	}
	return low
}
