# Enterprise RAG Platform: design

Status: **approved** on 2026-12-28. Changes made while building are listed in `docs/PROGRESS.md`.

How to read the numbers:

- **[target]** is a design goal for a real cluster, supported by arithmetic here.
- **[assumed]** is an input I chose. Replace it if you know better.
- **[spike]** was measured on this laptop on 2026-12-28 in a throwaway container. Section 3.4 gives the setup.
- Load-test results will go in `docs/RESULTS.md`, never here.

## 1. Requirements and non-goals

The platform answers staff questions from internal documents, using only documents the asker may read, with checked citations. If the evidence is missing, it says so. A support agent must not learn that a confidential contract exists.

**Users:** support, city operations, legal and finance staff in one company. The system is multi-tenant, so several companies or business units can share it without seeing each other.

**Rules that always hold** (R1 to R8) are defined in `PROMPT.md` section 5 and repeated in `CLAUDE.md`. Section 9 maps each one to a mechanism and a test.

**Non-goals:** OCR, SharePoint/Drive/Slack connectors, OpenSearch or a dedicated vector database, a frontend, Kubernetes, Terraform, multi-region, and any model tool use.

**What would make this a failure even if it runs:** a leak of restricted text or of a document's existence, a citation that was not in the context, or a design target reported as a measurement.

## 2. Capacity arithmetic

Your planning assumptions are consistent with each other. Working through them exposed two problems, marked **⚠**.

| Quantity | Arithmetic | Result |
|---|---|---|
| Chunks per document | 50M / 5M | 10 |
| Questions per user at peak | 50,000 users / 200 per s | one every 250 s per user, a heavy peak |
| Change rate, average | 100,000 / 86,400 s | 1.2 documents/s, 12 chunks/s |
| Change rate, busy hour | 10× average [assumed] | 12 documents/s, 120 chunks/s to embed |
| Full re-embed on model change | 50M / 120 per s | 4.8 days. At 1,000 chunks/s it is 14 hours |
| Index queries at peak | 200 × 2 retrievers | 400/s |
| Open answer streams at peak | 200/s × 8 s per answer [assumed] | 1,600 concurrent |
| HNSW index | 50M × 1,170 bytes [spike] | **59 GB**, should fit in RAM |
| Vectors, if stored as `vector` | 50M × (4 × 384 + 8) bytes | 77 GB |
| Vectors, stored as `halfvec` | 50M × (2 × 384 + 8) bytes | 39 GB |
| Chunk text | 50M × ~400 tokens × 4 bytes [assumed] | 80 GB |
| `tsvector` and GIN index | ~2 KB + ~0.8 KB per chunk [assumed] | ~140 GB |
| Total database | sum, using `halfvec` | roughly 320 GB, before old versions and WAL |

**⚠ Model cost.** Take 4,300 input tokens (3,500 evidence, 800 instructions and history) and 500 output tokens [assumed]. At the listed Claude Opus 5.6 price of $4 / $20 per million tokens, one question costs 4,300 × $4/M + 500 × $20/M = **$0.027**. A sustained 200/s peak is $5.40/s, or about **$19,600 per hour**. At 5 questions per user per day it is 250,000 × $0.027 = **$6,800 per day**. Thinking tokens are billed as output and would add to this. Cost, not retrieval, is the main limit at this scale. The answer cache, the evidence gate (no model call without evidence) and a configurable model all matter.

**⚠ First token under 2 s.** Claude Opus 5.6 always thinks before it answers, and thinking cannot be turned off. It also rejects `temperature`, so diagram 2's "low temperature" cannot be followed. I set effort to `low` explicitly and measure. The 2 s target may not hold with this model; the fake provider can only prove our own overhead.

**Production database shape [target].** One primary with at least 128 GB RAM, so the HNSW index stays in memory, plus read replicas for retrieval. `search_entries` is hash-partitioned by document into 16 parts of about 3.1M chunks, because a single 50M-row HNSW graph is slow to build and vacuum. Each question then probes 16 smaller indexes. At 3 ms CPU per probe [assumed], 200/s × 16 × 3 ms is about 10 cores for vector search. Permission checks always read the primary, because replica lag would delay revocation.

**Move away from PostgreSQL when** any of these is measured: filtered vector p95 above 150 ms with the index in RAM, vacuum of a partition taking longer than a day, or keyword quality below what BM25 gives on the evaluation set. The `Retriever` interface is the seam.

### Latency budget for retrieval [target, p95 300 ms]

| Step | Budget |
|---|---|
| Resolve groups and readable ACL sets | 10 ms |
| Embed the question | 60 ms |
| Vector and keyword search in parallel | 150 ms |
| Fusion | 5 ms |
| Authorised text load | 25 ms |
| Slack | 50 ms |

Reranking is measured separately. A cross-encoder on a laptop CPU over 40 chunks will probably exceed this budget by itself.

## 3. Architecture

### 3.1 Components

```mermaid
flowchart LR
  client[API client] --> api
  subgraph serving[Serving plane]
    api["rag api<br/>auth, limits, retrieval,<br/>context, SSE"]
  end
  subgraph ingestion[Ingestion plane]
    maint["rag worker maintenance<br/>outbox relay, connector sync,<br/>reconcile, retention"]
    ing["rag worker ingest<br/>validate, parse, chunk"]
    emb["rag worker embed<br/>embed, publish"]
  end
  folder[(Watched folder<br/>+ ACL files)] --> maint
  api --> pg[(PostgreSQL + pgvector<br/>source of truth)]
  api --> redis[(Redis<br/>queues, limits, caches)]
  maint --> pg
  maint -->|enqueue| redis
  redis --> ing
  redis --> emb
  ing --> pg
  emb --> pg
  api --> blob[(Blob store)]
  ing --> blob
  api --> embsvc[Embedder<br/>fake or local model]
  emb --> embsvc
  api --> rr[Reranker<br/>fake or local model]
  api --> llm[LLM provider<br/>fake or Anthropic]
  api & maint & ing & emb -.-> otel[OpenTelemetry traces<br/>Prometheus metrics]
```

One binary, `rag`, has the modes `api`, `worker --role=ingest|embed|maintenance`, `migrate`, `parse` (internal) and `eval`. Each mode is its own container and has its own connection pool, so a bulk re-index cannot use up the API's connections.

### 3.2 One question

```mermaid
sequenceDiagram
  participant U as User
  participant A as API
  participant P as PostgreSQL
  participant E as Embedder
  participant R as Reranker
  participant M as LLM
  U->>A: POST /questions (token, text)
  A->>A: verify token, rate limit, validate
  A->>P: groups, clearance, readable ACL sets
  A->>A: normalise, resolve follow-up
  A->>E: embed question
  par same database snapshot
    A->>P: vector search with filter (IDs only)
  and
    A->>P: keyword search with filter (IDs only)
  end
  A->>A: reciprocal rank fusion, top 40
  A->>P: check 2: load text, fresh snapshot, authoritative ACL
  A->>R: rerank permitted chunks
  A->>A: evidence gate, budget, citation map
  A->>P: check 3: re-authorise chosen chunks and history
  A->>M: instructions + question + delimited evidence
  loop stream
    M-->>A: tokens
    A->>A: drop unknown [S#], scan output
    A-->>U: SSE token / citation
  end
  A->>P: store answer, context IDs, usage, trace
  A-->>U: SSE done
```

### 3.3 One document

```mermaid
stateDiagram-v2
  [*] --> DISCOVERED
  DISCOVERED --> INGESTING: bytes stored
  INGESTING --> PROCESSING: validated
  PROCESSING --> CHUNKING: parsed
  CHUNKING --> EMBEDDING: chunks saved
  EMBEDDING --> INDEXED: publish transaction
  INDEXED --> SUPERSEDED: newer version published
  INGESTING --> RETRYING: error
  PROCESSING --> RETRYING: error
  CHUNKING --> RETRYING: error
  EMBEDDING --> RETRYING: error
  RETRYING --> INGESTING: resume the failed stage
  RETRYING --> FAILED: attempts used up or permanent error
  FAILED --> RETRYING: manual reprocess
  INDEXED --> DELETED
```

Each stage is one Asynq task. In a single transaction it saves its output, moves the state with a compare-and-set, and writes the next task to the outbox. A killed worker leaves either the whole step or nothing. `RETRYING` stores the stage to resume. Asynq redelivers a killed worker's task after its lease expires. A sweeper in the maintenance worker re-emits work for versions that have been idle too long, which also covers a lost Redis.

### 3.4 What the spike showed

Setup: pgvector 0.8.1, PostgreSQL 16, 60,000 random 384-dimension `halfvec` rows, 2 GB container. These are plan and row-count checks, not performance results. They will be repeated on the pinned versions in milestone 3.

| Question | Result | Consequence |
|---|---|---|
| Does keyword search use its GIN index with row-level security on? | **No.** Sequential scan of all 60,000 rows, 17 ms | Decision D3 |
| Same query inside a `SECURITY DEFINER` function that reads the tenant itself | Same 12 rows, under 1 ms | Decision D3 |
| Does vector search use HNSW with row-level security on? | Yes | No change needed |
| User can read 10% of chunks, 50 wanted | 6 rows with iterative scan off, 50 with it on | Iterative scan is required |
| User can read 0.05% of chunks, 30 wanted, all 30 exist | 0 rows with it off, **only 8 with it on** | Decision D4 |
| Same user, exact search through the ACL index | All 30 rows, 0.2 ms | Decision D4 |

## 4. Key mechanisms

### 4.1 Permissions

- An **ACL set** is a distinct list of principals (`grp:legal`, `usr:<id>`), stored once and shared by every document with the same list. A document points to one ACL set and has a classification from 0 (public) to 3 (restricted).
- For each question the API reads the user's groups and clearance from PostgreSQL, uncached, and turns them into a list of readable ACL-set IDs. A group removal therefore affects the very next question.
- **Check 1**, inside both retrievers: tenant, `acl_set_id = ANY(readable)`, classification ≤ clearance. Retrievers return IDs and scores, never text.
- **Check 2**, when loading text: joins `documents`, which holds the authoritative ACL, in a new snapshot. Text that fails never leaves the database, so it cannot reach the reranker, a trace or a log.
- **Check 3**, just before the prompt: the same check on the chosen chunks and on every source behind the conversation history.
- **History is a leak path.** An old answer may quote a document the user has since lost. Each stored answer keeps its context document IDs. If any is no longer readable, that turn is left out of the prompt and shown as withheld when the conversation is read.
- A document ACL change updates `documents` first, which makes checks 2 and 3 correct at once, then updates `search_entries` in batches. The lag of that second step is a metric with a 60 s alert.
- An answer already streaming when access is removed is allowed to finish. The rule covers new questions.

**Not revealing existence.** "Restricted" and "not found" follow the same code path and return the same status, body and wording. Unreadable documents return 404. Responses never include counts of filtered results. Duplicate uploads are compared only within the same source item, so an upload cannot reveal that someone else has the file. `ts_rank_cd` uses no corpus-wide statistics, so keyword scores do not leak them. A small timing difference may remain; I note it as a known limit.

### 4.2 Updates without a gap (R4)

`search_entries` contains only what is searchable now. Publishing is one transaction: lock the document row, stop if the document is deleted or a newer version is live, delete the old version's rows, insert the new rows, set `active_version`. Every database snapshot sees exactly one version.

The two retrievers run on two connections, which would normally have two snapshots and could mix versions. The first connection exports its snapshot with `pg_export_snapshot()` and the second imports it. Since each question then needs two connections at once, a semaphore of half the pool size is taken first. Without it, a full pool could deadlock.

Text loading uses a fresh snapshot for permissions but accepts the version that was retrieved, because `chunks` keeps superseded versions for 24 hours.

### 4.3 Index generations (R8)

An index generation fixes the embedding model, its version, dimensions, and the chunking strategy. `search_entries` is partitioned by generation, and each partition has a check constraint on vector dimensions. A query names exactly one generation and embeds with that generation's model. The code has no way to compare across them.

Changing models means: create a generation, fill it in the background at low priority while live updates write to both, verify counts and evaluation scores, then change one pointer row. Rollback is changing it back. Comparing two chunking strategies uses the same mechanism.

### 4.4 Choosing the vector plan

The API knows the user's readable ACL sets and keeps approximate chunk counts per set. Below a threshold (start at 20,000 chunks, tuned in milestone 3) it runs exact search over the ACL index. Above it, HNSW with strict iterative scan. If HNSW returns fewer rows than asked, a metric is raised, because that is silent recall loss.

### 4.5 Evidence gate (R7)

A fused rank score is not a confidence value. The gate uses the reranker score, or vector similarity plus query-term coverage when the reranker is down, with thresholds fitted on the evaluation set per generation. Below the lower threshold, the API returns "not found in the knowledge base" without calling the model. Between the two, it returns sources and asks for clarification.

### 4.6 Streaming with checked citations (R2)

Diagram 2 validates and then streams, which would delay the first token until the whole answer exists. Instead, a filter holds back text from each `[` until the marker is complete. `[S3]` is released if S3 is in the citation map; otherwise it is dropped and counted. Invented citations are never sent. Output scanning for secrets and personal data works on the same short buffer. If the model stops with a refusal or an error halfway, the stream ends with an explicit `error` event, never a silent cut.

A valid marker proves the source was in the context, not that the claim is true. The evaluation measures claim support separately.

### 4.7 Prompt injection (R6)

The strongest control is structural: **the model gets no tools**, permissions are decided before it runs, and it only ever sees text the user may read. A fully hijacked model can produce a wrong answer but cannot fetch, send or change anything. In addition, evidence is JSON-encoded inside delimiters with a random per-request value, instructions live only in the system prompt, and a scanner flags suspicious text at ingestion (lowering its rank, or quarantining the clear cases). The fake model has an "obedient" mode that follows injected instructions on purpose, so the tests prove the controls and not the model's good behaviour.

### 4.8 Caching

| Cache | Key | Value | TTL |
|---|---|---|---|
| Question embedding | tenant, model and version, question hash | vector | 24 h |
| Answer | tenant, hash of (readable ACL sets, clearance), generation, prompt version, model, question hash | answer, context chunk IDs and versions | 60 s |

A cached answer is served only after check 3 passes and every cited version is still the active one. Updates, deletions and revocations therefore take effect immediately, even if invalidation is lost. The TTL covers only the case of a new document that would have changed the answer. "Not found" replies and follow-up questions are never cached.

I rejected a tenant-wide "corpus version" in the key. At 1.2 changes/s it would invalidate everything about once a second.

### 4.9 When Redis is down

Rate limiting falls back to a stricter in-process limiter, so the service neither stops nor becomes unlimited. Caches are skipped. Uploads still succeed, because work waits in the PostgreSQL outbox.

### 4.10 Model and embedding providers

- **LLM:** interface `llm.Provider` with a scripted fake (default) and Anthropic through `anthropic-sdk-go/v2`, default model `claude-opus-5-6`, effort `low`, streaming. The API refuses to select the real provider unless `ANTHROPIC_API_KEY` is set. Before each call it reserves the worst-case cost against per-run token and paise caps, and stops when a cap is reached. `refusal` and `max_tokens` stop reasons are handled as distinct outcomes.
- **Confidential text and an outside API.** Claude Opus 5.6 requires 30-day data retention. By default, chunks classified confidential (2) or higher are not sent to an external provider; the user gets sources without a generated answer. A tenant setting can change this. See question 2 in section 14.
- **Embeddings:** Anthropic still has no embedding model (its docs, checked today, say so and point to Voyage AI). The fake hashes words into 384 dimensions, so related texts share words but not meaning. The real option is `BAAI/bge-small-en-v1.5` (384 dimensions, 512-token input limit) served locally by Hugging Face Text Embeddings Inference (TEI) on CPU.
- **Reranker:** a word-overlap fake, and `cross-encoder/ms-marco-MiniLM-L6-v2` on the same server software.

Retrieval quality with the fake embedder says nothing about semantic search. `RESULTS.md` will show fake and real figures in separate tables.

## 5. Data model

IDs are UUIDv7 unless noted. Every tenant table has `tenant_id`, leads its indexes with it, and has forced row-level security. The application role is neither owner nor superuser. The tenant is set per transaction from the verified identity.

| Table | Purpose and key columns | Indexes | Retention |
|---|---|---|---|
| `tenants` | settings, active generation | PK | kept |
| `users` | external subject, clearance, role | unique (tenant, subject) | kept, deactivated on leaving |
| `groups`, `group_members` | membership | PK (tenant, group, user); (tenant, user) | kept |
| `acl_sets` | sorted principals, hash | unique (tenant, hash); GIN (principals) | unused sets removed weekly |
| `sources` | connector type, config, cursor, last sync, last error | (tenant) | kept |
| `documents` | source, source item ID, title, ACL set, classification, active version, deleted_at | unique (tenant, source, source item); (tenant, id) for listing | tombstone kept 90 days |
| `document_versions` | number, content hash, source version, state, resume stage, attempts, blob key, stage times | unique (document, number); partial on unfinished states | superseded: 30 days |
| `chunks` | ID `doc#v7#c0002#<strategy>`, text, heading path, page, offsets, token count, text hash | PK; (tenant, version) | superseded: 24 h |
| `chunk_embeddings` | embeddings waiting for publish | PK (generation, chunk) | deleted at publish |
| `index_generations` | model, version, dimensions, strategy, status | one active per tenant | dropped 7 days after a switch |
| `search_entries` | generation, chunk, document, version, ACL set, classification, `halfvec`, `tsvector` | HNSW; GIN; (tenant, ACL set); (document) | live rows only |
| `conversations`, `messages` | question, answer, context document and chunk IDs, status | (tenant, user, id); (conversation, id) | 90 days, monthly partitions |
| `feedback` | rating, comment, triage state | unique (message, user) | 1 year |
| `retrieval_traces` | IDs, ranks, scores, stage times, no text | (tenant, trace ID) | 30 days, daily partitions |
| `llm_usage` | model, tokens, cost in paise | (tenant, time) | 13 months, monthly partitions |
| `audit_events` | actor, action, target, result | (tenant, time) | 1 year, monthly partitions |
| `outbox` | topic, payload, created, dispatched | partial on undispatched | 24 h after dispatch |
| `idempotency_keys` | key, request hash, response | PK (tenant, user, key) | 24 h |

- **Partitioning** is used only where old data is dropped in bulk or generations are swapped. At 250,000 questions a day, traces reach 7.5M rows a month, and dropping a partition is far cheaper than deleting rows.
- **Version rule (R5):** the document row is locked and the new content hash is compared with the latest version. Same content means no new version. Going back from B to A does create a version, because the content did change. An older version that finishes late goes straight to `SUPERSEDED`.
- **Chunk IDs** are deterministic and written as upserts.
- **Cost** is stored as token counts plus integer paise, rounded up. The price per million tokens and exchange rate come from config.

## 6. API

All routes except health, metrics and docs need a bearer token. Tenant and user come only from that token. Lists use keyset pagination (`?cursor=&limit=`, maximum 100).

| Method and path | Purpose |
|---|---|
| `POST /api/v1/questions` | Ask. SSE stream, or JSON with `Accept: application/json` |
| `GET /api/v1/conversations`, `GET /api/v1/conversations/{id}` | Own conversations only |
| `POST /api/v1/messages/{id}/feedback` | Rating and comment |
| `POST /api/v1/documents` | Multipart upload, needs `Idempotency-Key`, returns 202 |
| `GET /api/v1/documents`, `GET /api/v1/documents/{id}` | Readable documents and lifecycle state |
| `PUT /api/v1/documents/{id}/content` | New version |
| `PUT /api/v1/documents/{id}/acl` | Change permissions |
| `DELETE /api/v1/documents/{id}` | Delete |
| `GET /api/v1/documents/{id}/versions/{n}/file` | Original file, for opening a citation |
| `GET /api/v1/admin/failures`, `POST /api/v1/admin/failures/{id}/retry` | Dead letters |
| `POST /api/v1/admin/sources/{id}/sync`, `POST /api/v1/admin/reconcile` | Run now |
| `POST /api/v1/admin/generations`, `POST /api/v1/admin/generations/{id}/activate` | Re-index and switch |
| `PUT`, `DELETE /api/v1/admin/groups/{id}/members/{user}` | Membership, stands in for directory sync |
| `GET /livez`, `GET /readyz`, `GET /metrics`, `GET /docs` | Operations |

`/metrics` is served on a separate internal port. `/livez` checks only the process. `/readyz` checks PostgreSQL, and reports Redis as degraded without failing.

**SSE events**

| Event | Data |
|---|---|
| `meta` | `message_id`, `conversation_id`, `trace_id` |
| `token` | `text` |
| `citation` | `marker`, `document_id`, `title`, `version`, `section`, `page`, `excerpt`, `updated_at` |
| `done` | `status` (`answered`, `not_found`, `needs_clarification`, `sources_only`), `degraded` (list), `usage` |
| `error` | `code`, `message`, `retryable` |

**Internal tasks** (outbox to Asynq). Every payload has `outbox_id`, `tenant_id`, `trace_parent` and `schema: 1`. The outbox ID is the task ID, so a double dispatch is rejected by Asynq or absorbed by the handler.

| Task | Extra fields | Queue |
|---|---|---|
| `doc.ingest`, `doc.parse`, `doc.chunk` | `document_id`, `version`, `generation_id` | `ingest` |
| `doc.embed`, `doc.publish` | same | `embed`, or `embed_bulk` for re-indexing |
| `doc.delete`, `acl.propagate` | `document_id`, `acl_revision` | `critical` |
| `source.sync`, `index.reconcile`, `retention.run` | `source_id` or none | `maintenance` |

## 7. Failures

| What breaks | How we detect it | What the system does | What the user sees |
|---|---|---|---|
| Embedding service, at question time | timeout, circuit breaker | keyword search only | answer, `degraded: ["vector"]` |
| Embedding service, at ingestion | task errors, queue age | retry with backoff; old version stays live | old content until it recovers |
| Reranker | timeout, breaker | use fused order; gate uses similarity thresholds | answer, `degraded: ["rerank"]` |
| Model, before the first token | timeout, breaker, refusal | one retry if retryable, then sources only | cited passages, `sources_only` |
| Model, mid-stream | stream error, idle timeout | keep partial text marked incomplete, never cache it | partial text, then `error` |
| Cost cap reached | reservation fails | no model call | `sources_only` |
| One retriever fails | query error | use the other | answer, `degraded` |
| PostgreSQL down | `/readyz`, pool errors | reject at once, no stale answers | 503 with `Retry-After` |
| Redis down | ping, limiter errors | section 4.9 | nothing, or slower |
| Worker killed | lease expiry, sweeper | step runs again, idempotent | short delay |
| Poison document | attempts used up, permanent error | `FAILED`, listed in failures | uploader sees state and reason |
| Parser hangs or crashes | child process timeout, memory limit | process killed, permanent failure | as above |
| Outbox stuck | age of oldest row | alert | freshness delay |
| Index differs from documents | reconciliation | repair and count | nothing |
| Folder unreadable or suddenly empty | listing error, more than 30% missing | **stop, do not delete**, alert | nothing |
| Client disconnects | request context cancelled | cancel the model call | not applicable |
| API overloaded | concurrency limit | shed load | 429 or 503 with `Retry-After` |

The "suddenly empty" rule matters: an unmounted folder looks exactly like someone deleting every document.

## 8. Trust boundaries and threats

| Boundary | What crosses it | Main threats | Controls |
|---|---|---|---|
| Client to API | token, question, files | forged identity, tenant swapping, oversized input | signature, issuer and expiry checks; tenant from the token only; size limits; rate limits per tenant and user |
| Source to ingestion | untrusted files | parser exploits, zip and XML bombs, path traversal, fake MIME types | magic-byte check, size and expansion limits, parsing in a child process with time and memory limits, resolved paths kept inside the root |
| Application to database | queries | missing tenant filter | row-level security under a non-owner role; `SECURITY DEFINER` functions that take no tenant argument |
| Documents to prompt | untrusted text | injection, fake citations | section 4.7 |
| API to model provider | permitted text | confidential data leaving, runaway cost | classification policy, caps, no logging of prompts |
| Model to user | untrusted output | invented sources, leaked secrets, active content | citation filter, output scan, plain text only |
| Operators to telemetry | IDs, scores | restricted text in logs | traces hold IDs only; a test plants a marker string and searches all logs, spans, metrics and caches for it |

**Local limits, stated openly:** no TLS between local containers, no encryption at rest, secrets in environment variables. Malware scanning is an interface with a fake that detects the standard EICAR test file. Production needs TLS, KMS-backed encryption, a secret manager and a real scanner.

## 9. Rules, mechanisms and tests

| Rule | Mechanism | Test that fails if it breaks |
|---|---|---|
| R1 | three checks, row-level security, IDs-only retrieval | `TestR1_*`: marker string in a restricted document, searched for in reranker input, prompt, Redis, spans, logs, answer and history; random ACLs compared with a simple reference implementation |
| R2 | citation map and stream filter | `TestR2_*`: invented, malformed and split-across-token markers |
| R3 | delete transaction, reconciliation | `TestR3_*`: delete, then inspect every store; damage each index by hand and expect repair |
| R4 | publish transaction, shared snapshot | `TestR4_*`: continuous questions during hundreds of updates; never zero, never both |
| R5 | version rule, deterministic IDs | `TestR5_*`: run every task twice and concurrently, compare row counts |
| R6 | no tools, delimiting, check order | `TestR6_*`: obedient fake model with injected documents |
| R7 | evidence gate | `TestR7_*`: unanswerable and restricted-only questions give identical replies |
| R8 | generation partitions and constraints | `TestR8_*`: wrong dimensions rejected; switch during live questions |

## 10. Diagram coverage

**Build** means as drawn, apart from differences noted. **Simplify** means a smaller version. **Skip** means not built.

### Diagram 1: ingestion and indexing

| Panel | Item | Mark | Reason |
|---|---|---|---|
| A | Files: PDF, DOCX, Markdown, HTML | build | in scope |
| A | PPTX, XLSX, scans, images | skip | not in scope; rejected with a clear reason |
| A | Enterprise apps, chat, external sources | skip | connector interface only |
| B | Source connectors, scheduled sync, health | build | upload and watched folder |
| B | OAuth, vault, webhooks, throttling | skip | nothing local needs them; described in the interface docs |
| B | Change detection: new, modified, deleted, permission | build | hash and ACL file comparison |
| B | Identifiers preserved end to end | build | |
| B | Discovery, ingestion API, queue, workers | build | Asynq in place of Kafka, with an outbox |
| C1 | Validation, MIME, size, duplicates | build | duplicates only within one source item, to avoid revealing others |
| C1 | Malware scanning | simplify | interface with a test-file fake |
| C2 | Parsing with headings, pages, tables | build | PDF headings are inferred from font size; PDF tables become plain text |
| C3 | OCR and multimodal | skip | excluded; a PDF without text fails with `no_text_layer` |
| C4 | Normalisation, repeated header removal | build | |
| C5 | Metadata enrichment and envelope | build | |
| D | Chunk records and deterministic IDs | build | |
| D | Strategies | simplify | structure-aware and fixed-size with overlap, compared by evaluation |
| E | Embedding service, batching, retries, model records | build | |
| F | Document, object and metadata storage | build | blob store on disk behind an interface (D7) |
| F | Keyword index with BM25 | simplify | PostgreSQL `ts_rank_cd`, **not BM25**: no inverse document frequency and different length handling |
| F | Vector index | build | pgvector HNSW |
| G | Orchestrator, retry, dead letters, all states | build | state in PostgreSQL, no Temporal |
| H | Update, delete, ACL propagation, reconciliation | build | |

### Diagram 2: online path

| Panel | Item | Mark | Reason |
|---|---|---|---|
| A | API entry, auth, limits, validation, tenant | build | |
| A | Web app, chat interface | skip | no frontend |
| B | Normalisation, intent | simplify | rules, no spelling correction |
| B | Entities, dates, filters | simplify | explicit request filters only |
| B | Follow-up resolution | build | rules using the previous question and cited titles |
| B | Expansion | simplify | tenant acronym list |
| B | Multi-query, HyDE, model rewriting | skip | extra cost and latency with no evidence yet that they help |
| C | Permission context and compiled filter | build | as ACL-set IDs |
| D | Two parallel branches | build | sharing one snapshot |
| E | RRF, dedupe | build | k = 60 |
| E | Weighted fusion | skip | an alternative to RRF; revisit with evaluation |
| F | Reranker, threshold, duplicate suppression | build | |
| F | Model-based reranking | skip | slower and costlier |
| G | ACL re-check, budget, citation map, ordering | build | |
| G | Neighbouring chunks | simplify | only if the budget allows; same permission check |
| G | Compression, summaries | skip | optional in the diagram, and would weaken citation checks |
| H | Prompt builder, provider, streaming | build | |
| H | Per-task model selection, low temperature | simplify | model per tenant; `temperature` is rejected by Opus 5.6 |
| I | Citations and provenance | build | opens the original version; page number returned |
| J | Output and citation validation, safety | build | during the stream, not before it (section 4.6) |
| J | Quote matching, claim support | simplify | measured in evaluation, not enforced live |
| J | Fallbacks: no documents, low confidence, denied, outside | build | |
| J | Contradictory evidence | simplify | sources carry dates and the prompt asks for both; no detector |
| J | Suggested follow-ups | skip | not requested |
| J | Feedback | build | exported for review into the evaluation set |

### Diagram 3: security, scale and operations

| Panel | Item | Mark | Reason |
|---|---|---|---|
| A | Tenant resolver, organisation, access control | build | modules in one service, not separate services |
| A | Shared index with enforced filter | build | plus row-level security |
| A | Namespace or database per tenant | skip | described as an option for regulated tenants |
| A | Usage metering | simplify | tokens, cost and questions; no storage billing |
| B | Identity provider | build | Clerk and a local issuer |
| B | User and group sync | simplify | admin API in place of SCIM |
| B | Roles, clearance, document ACLs, inheritance | build | roles `member` and `admin`; admin does not bypass document ACLs |
| B | Region and department attributes | simplify | expressed as groups |
| C | Trust boundaries, audit log | build | |
| C | Encryption, secrets | simplify | documented for production (section 8) |
| C | PII detection | simplify | patterns for phone, email, PAN and card numbers; raises a flag |
| C | Residency, access reviews | skip | needs real infrastructure and people |
| C | Controls before a third-party model | build | classification policy |
| D | Scanning, separation, output filtering | build | |
| D | Tool authorisation | skip | there are no tools |
| E | Scheduled sync, versions, deletion, reconciliation | build | |
| E | Event-driven updates | simplify | uploads are immediate; folder is polled |
| E | Database change capture | skip | no database source |
| E | Full re-index, freshness metrics | build | |
| F | Two planes, separate pools, caches | build | |
| F | LLM gateway | simplify | limits, breaker and fallback in-process |
| F | Autoscaling, GPU pool, clusters | skip | production topology only |
| G | Offline evaluation, retrieval metrics | build | Recall@k, Precision@k, MRR, NDCG |
| G | Generation metrics | simplify | citation correctness and claim support by rules; no model judge by default |
| G | Human review | simplify | feedback export; no review tool |
| H | One trace per question, telemetry, stage-by-stage debugging | build | IDs and scores only |
| H | Dashboards | simplify | metrics and alert rules; no Grafana boards |

## 11. Decisions

| # | Decision | Rejected alternative | Why |
|---|---|---|---|
| D1 | One PostgreSQL for metadata, keywords and vectors | OpenSearch plus a vector database | publish, delete and ACL change are each one transaction, so R3 and R4 are simple. Limits are in section 2 |
| D2 | Interned ACL sets | principals array on every chunk | one integer comparison per candidate, and it allows D4 |
| D3 | Keyword search inside `SECURITY DEFINER` functions that read the tenant from the session | marking the text-match operator `LEAKPROOF`; or no row-level security on this table | the first needs superuser rights, often unavailable on managed databases, and is a claim I cannot prove; the second loses the second barrier |
| D4 | Switch between exact and HNSW search by readable chunk count | HNSW always | it silently misses results for users with narrow access [spike] |
| D5 | Only live rows in `search_entries`, replaced in one transaction | an `is_live` flag on chunks | no filter to forget, smaller index |
| D6 | Outbox and state in PostgreSQL, Asynq only for delivery | Asynq as the record, or Temporal | Redis may be lost; Temporal is heavy for five steps |
| D7 | Blob store on a shared disk volume, behind an S3-shaped interface | MinIO | MinIO's community edition is archived and gets no security fixes |
| D8 | Watched folder by polling | S3 bucket; `fsnotify` | needs no extra service; file events are unreliable across Windows and Docker mounts |
| D9 | Echo v4 | Echo v5 | matches the boilerplate; v4 is still released |
| D10 | Parse in a child process | parse in the worker | Go cannot stop a stuck goroutine or cap its memory |
| D11 | Go load generator | k6 | reads SSE stage timings directly, and nothing to install |
| D12 | Validate cached answers when read | rely on invalidation messages | a lost message must not become a leak |
| D13 | `pgx` pool settings `MaxConns`, `MinConns`, lifetimes | copying `MaxIdleConns` | `pgxpool` has no maximum-idle setting; the config name would mislead |

## 12. Boilerplate findings

I read `apps/backend` at `ff3656a`. All 12 problems in your list are real. I also found these, to be fixed in milestone 1:

1. The database password is escaped with `url.QueryEscape`, which turns a space into `+`, and the user name is not escaped. Some valid credentials fail.
2. `extractValidationErrors` type-asserts any other error to `CustomValidationErrors` and panics.
3. If HTTP shutdown times out, `Shutdown` returns early and never closes the database or the workers.
4. `ContextEnhancer` runs before authentication, so its logger never has the user ID.
5. The rate limiter runs before the request ID is set, so its log lines have an empty one.
6. A client's `X-Request-ID` is accepted with any length or content and written to logs.
7. `/status` returns raw database error text to anyone.
8. Environment names contain dots (`BOILERPLATE_SERVER.PORT`), which shells cannot export. I will use `RAG_SERVER__PORT`.
9. `.golangci.yml` lists linters that I believe version 2 merged or moved (`gosimple`, `stylecheck`, `typecheck`, `goimports`). To confirm when the linter is installed.
10. The API docs page loads an unpinned script from a CDN. I will pin and vendor it.

**Pinned versions** (looked up today): Go 1.27.5, Echo 4.16.6, pgx 5.14.1, tern 2.4.3, Asynq 0.26.0, go-redis 9.24.1, koanf 2.4.1, zerolog 1.35.1, testify 1.12.1, Testcontainers 0.45.0, Clerk 2.12.0, OpenTelemetry 1.48.0, Prometheus client 1.25.0, Anthropic SDK 2.27.0, pgvector 1.0.0 on PostgreSQL 18, TEI 1.10.1. The Redis version is pinned in milestone 1.

pgvector 1.0.0 is three weeks old. If milestone 3 finds a problem, 0.8.7 is the fallback, and it supports everything used here.

## 13. Local environment, evaluation and milestones

**Memory limits:** PostgreSQL 2.5 GB, Redis 256 MB, API 512 MB, ingest worker 512 MB, embed worker 256 MB, maintenance worker 128 MB, Prometheus 256 MB, Jaeger 256 MB. That is 4.7 GB by default. The optional `models` profile adds two TEI servers at 600 MB each, for 5.9 GB. Docker currently has 7.4 GB in total, and its built-in Kubernetes and two of your other containers are using part of it.

**Ports:** API 18600, metrics 18601, PostgreSQL 18610, Redis 18611, Prometheus 18620, Jaeger 18621, TEI 18630 and 18631.

**Synthetic corpus:** about 150 hand-structured documents for a fictional delivery company across support, operations, legal and finance, in all four formats, including restricted contracts, near-duplicates, conflicting versions and injected instructions. A generator expands templates to 200,000 chunks for load tests.

**Evaluation set:** about 120 questions with the exact supporting passage as ground truth. Passages, not chunk IDs, so different chunking strategies can be compared. It includes unanswerable, restricted-only, exact-code, paraphrase and follow-up questions. The same author writes documents and questions, so scores will be optimistic compared with real users. CI fails if scores fall below the committed baseline.

| Milestone | Contents | Finished when |
|---|---|---|
| 1. Foundation | corrected boilerplate, modes, auth, tenants, groups, ACL sets, upload, blob store, outbox, Compose, CI | every boilerplate fix has a test; tenant isolation tests pass |
| 2. Ingestion | four parsers, two chunkers, embedders, lifecycle, retries, dead letters, folder connector, corpus | R5 passes; a worker killed at each stage recovers |
| 3. Retrieval | filters, both retrievers, fusion, rerankers, evaluation | R1 and R8 pass; spike repeated on pinned versions; strategies compared |
| 4. Answers | context, providers, streaming, citations, fallbacks, follow-ups, feedback | R2 and R7 pass; long streams survive |
| 5. Freshness and safety | updates, deletion, ACL propagation, reconciliation, injection, caches, generation switch | R3, R4 and R6 pass |
| 6. Proof | failure suite, load tests, `RESULTS.md`, `RUNBOOK.md`, README, demo | every item in `PROMPT.md` section 10 is checked |

## 14. Open questions

1. **Tools to install.** `golangci-lint`, `govulncheck` and Task are missing. The commands are in the summary. tern runs as a library and the load generator is Go, so the tern CLI and k6 are not needed.
2. **Confidential text and the Anthropic API.** The default is never to send classification 2 or higher. With the real provider, a lawyer asking about a confidential contract would get cited passages but no written answer. The fake provider is not affected.
3. **Local models.** The real embedder and reranker need a TEI container image and two model downloads from Hugging Face. Without them, retrieval quality can be measured only with the fake embedder, which is not meaningful for semantic search.
