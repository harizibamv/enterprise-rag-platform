//go:build integration

package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/hibiken/asynq"
	"github.com/jackc/pgx/v5"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"enterprise-rag-platform/backend/internal/config"
	"enterprise-rag-platform/backend/internal/lib/auth"
	"enterprise-rag-platform/backend/internal/lib/llm"
	"enterprise-rag-platform/backend/internal/lib/queue"
	"enterprise-rag-platform/backend/internal/lib/telemetry"
	"enterprise-rag-platform/backend/internal/model"
	"enterprise-rag-platform/backend/internal/server"
	ragtest "enterprise-rag-platform/backend/internal/testing"
)

type env struct {
	t      *testing.T
	cfg    *config.Config
	url    string
	stores *server.Stores
	owner  *pgx.Conn
	local  *auth.Local
	logs   *syncBuffer
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func newEnv(t *testing.T, change func(*config.Config)) *env {
	t.Helper()
	_, owner, dbCfg := ragtest.Database(t)
	cfg := config.Default()
	cfg.Env, cfg.Database, cfg.Redis.Address, cfg.Blob.Root = "test", dbCfg, ragtest.RedisAddress(t), t.TempDir()
	cfg.Auth.LocalSecret = strings.Repeat("k", 32)
	if change != nil {
		change(&cfg)
	}
	stores, err := server.OpenStores(t.Context(), &cfg)
	require.NoError(t, err)
	local, err := auth.NewLocal("test", cfg.Auth.LocalSecret, time.Hour, time.Now)
	require.NoError(t, err)
	logs := &syncBuffer{}
	srv := httptest.NewServer(server.NewAPI(&cfg, stores, local, &llm.Fake{}, telemetry.NewMetrics(), zerolog.New(logs)))
	t.Cleanup(func() { srv.Close(); _ = stores.Close(context.Background()) })
	return &env{t: t, cfg: &cfg, url: srv.URL, stores: stores, owner: owner, local: local, logs: logs}
}

func (e *env) tenant(external string) uuid.UUID {
	id := uuid.New()
	_, err := e.owner.Exec(e.t.Context(), "INSERT INTO tenants (id, external_id, name) VALUES ($1, $2, $2)", id, external)
	require.NoError(e.t, err)
	return id
}

func (e *env) user(tenant uuid.UUID, org, name, role string, clearance int, groups ...string) (id uuid.UUID, token string) {
	id = uuid.New()
	ctx := e.t.Context()
	_, err := e.owner.Exec(ctx, "INSERT INTO users (tenant_id, id, subject, role, clearance) VALUES ($1, $2, $3, $4, $5)", tenant, id, name, role, clearance)
	require.NoError(e.t, err)
	for _, g := range groups {
		_, err = e.owner.Exec(ctx, "INSERT INTO groups VALUES ($1, $2) ON CONFLICT DO NOTHING", tenant, g)
		require.NoError(e.t, err)
		_, err = e.owner.Exec(ctx, "INSERT INTO group_members VALUES ($1, $2, $3)", tenant, g, id)
		require.NoError(e.t, err)
	}
	token, err = e.local.Issue(auth.Identity{Organisation: org, Subject: name})
	require.NoError(e.t, err)
	return id, token
}

type reply struct {
	status int
	body   string
	header http.Header
}

func (e *env) call(method, path, token, contentType string, body io.Reader, headers ...string) reply {
	req, err := http.NewRequestWithContext(e.t.Context(), method, e.url+path, body)
	require.NoError(e.t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(e.t, err)
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	require.NoError(e.t, err)
	return reply{res.StatusCode, string(b), res.Header}
}

func form(t *testing.T, content string, fields ...string) (string, io.Reader) {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	for i := 0; i+1 < len(fields); i += 2 {
		require.NoError(t, w.WriteField(fields[i], fields[i+1]))
	}
	f, err := w.CreateFormFile("file", "../../etc/policy.md")
	require.NoError(t, err)
	_, err = io.WriteString(f, content)
	require.NoError(t, err)
	require.NoError(t, w.Close())
	return w.FormDataContentType(), &b
}

func (e *env) upload(token, key, title, content string, classification int, principals ...string) reply {
	fields := []string{"title", title, "classification", strconv.Itoa(classification)}
	for _, p := range principals {
		fields = append(fields, "principals", p)
	}
	ct, body := form(e.t, content, fields...)
	return e.call(http.MethodPost, "/api/v1/documents", token, ct, body, "Idempotency-Key", key)
}

func (e *env) created(r reply) string {
	require.Equal(e.t, 202, r.status, r.body)
	var out struct {
		ID string `json:"document_id"`
	}
	require.NoError(e.t, json.Unmarshal([]byte(r.body), &out))
	return out.ID
}

func TestR1_RestrictedAndMissingDocumentsLookTheSame(t *testing.T) {
	e := newEnv(t, nil)
	acme, other := e.tenant("acme"), e.tenant("other")
	_, lawyer := e.user(acme, "acme", "lawyer", "member", 3, "legal")
	_, agent := e.user(acme, "acme", "agent", "member", 1, "support")
	_, admin := e.user(acme, "acme", "admin", "admin", 3)
	_, outsider := e.user(other, "other", "lawyer", "admin", 3, "legal")

	secret := e.created(e.upload(lawyer, "k1", "Contract Zanzibar", "terms", 3, "grp:legal"))
	missing := uuid.Must(uuid.NewV7()).String()
	require.Equal(t, 200, e.call("GET", "/api/v1/documents/"+secret, lawyer, "", nil).status)

	for name, token := range map[string]string{"agent": agent, "admin without access": admin, "other tenant": outsider} {
		for _, route := range [][2]string{
			{"GET", "/api/v1/documents/%"}, {"DELETE", "/api/v1/documents/%"}, {"GET", "/api/v1/documents/%/versions/1/file"},
			{"PUT", "/api/v1/documents/%/content"}, {"PUT", "/api/v1/documents/%/acl"},
		} {
			send := func(id string) reply {
				path := strings.ReplaceAll(route[1], "%", id)
				if strings.HasSuffix(path, "/content") {
					ct, body := form(t, "x")
					return e.call(route[0], path, token, ct, body)
				}
				return e.call(route[0], path, token, "application/json", strings.NewReader(`{"principals":["org:all"],"classification":0}`))
			}
			a, b := send(secret), send(missing)
			require.Equal(t, 404, a.status, "%s %v", name, route)
			require.Equal(t, b.status, a.status)
			require.Equal(t, b.body, a.body)
		}
		require.NotContains(t, e.call("GET", "/api/v1/documents", token, "", nil).body, "Zanzibar", name)
	}
	require.NotContains(t, e.logs.String(), "Zanzibar", "titles are not logged")
	require.Contains(t, e.logs.String(), acme.String())
	require.Contains(t, e.logs.String(), "trace_id")
}

func TestMembershipChangeAppliesToTheNextRequest(t *testing.T) {
	e := newEnv(t, nil)
	acme := e.tenant("acme")
	_, admin := e.user(acme, "acme", "admin", "admin", 3, "legal")
	id, agent := e.user(acme, "acme", "agent", "member", 3)
	doc := "/api/v1/documents/" + e.created(e.upload(admin, "k", "Policy", "text", 2, "grp:legal"))
	member := "/api/v1/admin/groups/legal/members/" + id.String()

	require.Equal(t, 404, e.call("GET", doc, agent, "", nil).status)
	require.Equal(t, 403, e.call("PUT", member, agent, "", nil).status, "members cannot grant themselves access")
	require.Equal(t, 204, e.call("PUT", member, admin, "", nil).status)
	require.Equal(t, 200, e.call("GET", doc, agent, "", nil).status)
	require.Equal(t, 403, e.call("DELETE", doc, agent, "", nil).status, "reading is not managing")
	require.Equal(t, 204, e.call("DELETE", member, admin, "", nil).status)
	require.Equal(t, 404, e.call("GET", doc, agent, "", nil).status)
}

func TestUploadRules(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Limits.MaxUploadBytes = 1 << 20 })
	acme := e.tenant("acme")
	_, agent := e.user(acme, "acme", "agent", "member", 1, "support")

	first := e.upload(agent, "k1", "Refunds", "v1", 1, "grp:support")
	id := e.created(first)
	require.Equal(t, first.body, e.upload(agent, "k1", "Refunds", "v1", 1, "grp:support").body, "a retry returns the first result")
	require.Equal(t, 409, e.upload(agent, "k1", "Refunds", "different", 1, "grp:support").status)
	require.Equal(t, 400, e.upload(agent, "", "Refunds", "v1", 1, "grp:support").status, "key required")
	require.Equal(t, 400, e.upload(agent, "k2", "T", "x", 3, "grp:support").status, "above own clearance")
	require.Equal(t, 400, e.upload(agent, "k3", "T", "x", 1, "grp:legal").status, "without own access")
	require.Equal(t, 400, e.upload(agent, "k4", "T", "x", 1, "grp:support", "grp:nope").status, "unknown group")
	require.Equal(t, 400, e.upload(agent, "k5", "T", "", 1, "grp:support").status, "empty file")
	require.Equal(t, 413, e.upload(agent, "k6", "T", strings.Repeat("x", 3<<20), 1, "grp:support").status, "too large")

	replace := func(content string) string {
		ct, body := form(t, content)
		return e.call("PUT", "/api/v1/documents/"+id+"/content", agent, ct, body).body
	}
	require.Contains(t, replace("v1"), `"unchanged":true`)
	require.Contains(t, replace("v2"), `"version":2`)
	require.Contains(t, replace("v1"), `"version":3`, "going back is a change too")

	file := e.call("GET", "/api/v1/documents/"+id+"/versions/2/file", agent, "", nil)
	require.Equal(t, "v2", file.body)
	require.Equal(t, `attachment; filename=policy.md`, file.header.Get("Content-Disposition"))
	require.Equal(t, "nosniff", file.header.Get("X-Content-Type-Options"))

	var versions, blobs int
	require.NoError(t, e.owner.QueryRow(t.Context(), "SELECT count(*) FROM document_versions").Scan(&versions))
	require.NoError(t, e.stores.Blobs.List(t.Context(), acme.String(), func(string) error { blobs++; return nil }))
	require.Equal(t, 3, versions)
	require.Equal(t, 3, blobs, "refused and repeated uploads leave no blob behind")
}

func TestR5_ParallelUploadsWithOneKeyCreateOneDocument(t *testing.T) {
	e := newEnv(t, nil)
	acme := e.tenant("acme")
	_, agent := e.user(acme, "acme", "agent", "member", 1, "support")
	ids := make([]string, 8)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() { ids[i] = e.upload(agent, "same", "T", "x", 1, "grp:support").body })
	}
	wg.Wait()
	for _, id := range ids {
		require.Equal(t, ids[0], id)
	}
	var n int
	require.NoError(t, e.owner.QueryRow(t.Context(), "SELECT count(*) FROM documents").Scan(&n))
	require.Equal(t, 1, n)
}

func TestListUsesKeysetPagination(t *testing.T) {
	e := newEnv(t, nil)
	acme := e.tenant("acme")
	_, agent := e.user(acme, "acme", "agent", "member", 1, "support")
	for i := range 5 {
		e.created(e.upload(agent, strconv.Itoa(i), "D"+strconv.Itoa(i), "x", 1, "org:all"))
	}
	var titles []string
	for cursor := ""; ; {
		r := e.call("GET", "/api/v1/documents?limit=2&cursor="+cursor, agent, "", nil)
		require.Equal(t, 200, r.status, r.body)
		var page model.Page[model.Document]
		require.NoError(t, json.Unmarshal([]byte(r.body), &page))
		for _, d := range page.Items {
			titles = append(titles, d.Title)
		}
		if cursor = page.NextCursor; cursor == "" {
			break
		}
	}
	require.Equal(t, []string{"D4", "D3", "D2", "D1", "D0"}, titles)
	require.Equal(t, 400, e.call("GET", "/api/v1/documents?limit=1000", agent, "", nil).status)
}

func TestRequestsNeedAValidIdentity(t *testing.T) {
	e := newEnv(t, nil)
	acme := e.tenant("acme")
	id, token := e.user(acme, "acme", "leaver", "member", 1)
	unknown, err := e.local.Issue(auth.Identity{Organisation: "nobody", Subject: "x"})
	require.NoError(t, err)
	require.Equal(t, 401, e.call("GET", "/api/v1/documents", "bad", "", nil).status)
	require.Equal(t, 403, e.call("GET", "/api/v1/documents", unknown, "", nil).status)
	require.Equal(t, 200, e.call("GET", "/api/v1/documents", token, "", nil).status)
	_, err = e.owner.Exec(t.Context(), "UPDATE users SET active = false WHERE id = $1", id)
	require.NoError(t, err)
	require.Equal(t, 403, e.call("GET", "/api/v1/documents", token, "", nil).status)
}

// Boilerplate problem 6: the limiter was per process and per IP address.
func TestRateLimitIsSharedAndPerUser(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Limits.RequestsPerMinute = 3 })
	acme := e.tenant("acme")
	_, a := e.user(acme, "acme", "a", "member", 1)
	_, b := e.user(acme, "acme", "b", "member", 1)
	second := httptest.NewServer(server.NewAPI(e.cfg, e.stores, e.local, &llm.Fake{}, telemetry.NewMetrics(), zerolog.Nop()))
	defer second.Close()
	first := e.url
	for i := range 3 {
		e.url = []string{first, second.URL}[i%2]
		require.Equal(t, 200, e.call("GET", "/api/v1/documents", a, "", nil).status)
	}
	r := e.call("GET", "/api/v1/documents", a, "", nil)
	require.Equal(t, 429, r.status)
	require.NotEmpty(t, r.header.Get("Retry-After"))
	require.Equal(t, 200, e.call("GET", "/api/v1/documents", b, "", nil).status)
}

func TestRequestIDIsBounded(t *testing.T) {
	e := newEnv(t, nil)
	require.Equal(t, "abc-1", e.call("GET", "/livez", "", "", nil, "X-Request-ID", "abc-1").header.Get("X-Request-ID"))
	require.Len(t, e.call("GET", "/livez", "", "", nil, "X-Request-ID", strings.Repeat("x", 5000)).header.Get("X-Request-ID"), 36)
}

// Work is recorded with the document, so it survives a Redis outage and is delivered once.
func TestOutboxDeliversAfterRedisRecovers(t *testing.T) {
	e := newEnv(t, nil)
	acme := e.tenant("acme")
	_, agent := e.user(acme, "acme", "agent", "member", 1, "support")
	id := e.created(e.upload(agent, "k", "T", "x", 1, "org:all"))

	broken := queue.NewRedis(config.Redis{Address: "127.0.0.1:1"})
	defer func() { _ = broken.Close() }()
	_, err := queue.NewRelay(e.stores.DB, broken, telemetry.NewMetrics(), zerolog.Nop()).DispatchOnce(t.Context())
	require.Error(t, err)

	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			_, err := queue.NewRelay(e.stores.DB, e.stores.Redis, telemetry.NewMetrics(), zerolog.Nop()).DispatchOnce(t.Context())
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	require.Equal(t, 1, e.pending(id))
}

func (e *env) pending(document string) (n int) {
	tasks, err := asynq.NewInspectorFromRedisClient(e.stores.Redis).ListPendingTasks(model.QueueIngest, asynq.PageSize(1000))
	require.NoError(e.t, err)
	for _, task := range tasks {
		if strings.Contains(string(task.Payload), document) {
			n++
		}
	}
	return n
}

// A restored or recreated database counts from 1 again while Redis still remembers old task IDs.
func TestOutboxSurvivesADatabaseReset(t *testing.T) {
	for range 2 {
		e := newEnv(t, nil)
		_, agent := e.user(e.tenant("acme"), "acme", "agent", "member", 1, "support")
		id := e.created(e.upload(agent, "k", "T", "x", 1, "org:all"))
		_, err := queue.NewRelay(e.stores.DB, e.stores.Redis, telemetry.NewMetrics(), zerolog.Nop()).DispatchOnce(t.Context())
		require.NoError(t, err)
		require.Equal(t, 1, e.pending(id))
	}
}
