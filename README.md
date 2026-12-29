# Enterprise RAG Platform

Ask questions in plain language over a company's internal documents, and get an answer with sources that uses **only the documents you are allowed to read**. Written in Go, runs on one computer, and costs nothing to try: the default model is a deterministic fake.

The demo company, Kettleway, is a fictional food-delivery business. All of its documents are generated.

## The problem

Search over internal documents is easy to demonstrate and hard to trust. Three things usually go wrong: people see text they should not, answers sound right without a source, and documents that were changed or deleted keep turning up. This project is built around eight rules that rule those out, each with tests named after it. They are listed in [docs/PROGRESS.md](docs/PROGRESS.md).

## Quick start

You need Docker with about 5 GB of memory available, and [Task](https://taskfile.dev).

```sh
cd apps/backend
task up      # build and start everything
task demo    # create the demo company and show the main promises
```

The demo asks one question as a support agent and as a lawyer and gets two different, cited answers. It then changes a policy and shows the new answer, removes the lawyer's access and shows it disappear, and asks something that no document answers.

| Address | What |
|---|---|
| <http://localhost:18600/docs> | API |
| <http://localhost:18621> | traces (Jaeger) |
| <http://localhost:18620> | metrics and alerts (Prometheus) |

Ask your own question:

```sh
TOKEN=$(docker compose -f ../../compose.yaml run --rm api token --org=kettleway --sub=support)
curl -N localhost:18600/api/v1/questions -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" -d '{"question":"How long are gift cards valid?"}'
```

`task models` starts real local embedding and reranking models (BAAI/bge-small-en-v1.5 and ms-marco-MiniLM-L6-v2). The real Claude API is used only with `RAG_LLM__PROVIDER=anthropic` and `ANTHROPIC_API_KEY`. That costs money, and a cap on tokens and cost applies to each process.

## System architecture

### High-level overview

```mermaid
flowchart LR
  client[Client] --> api
  subgraph serving[Serving]
    api["API<br/>identity, limits, search,<br/>evidence check, streaming"]
  end
  subgraph ingestion[Ingestion]
    maint["Maintenance worker<br/>outbox, folder sync,<br/>repair, retention"]
    ing["Ingest worker<br/>check, scan, parse, chunk"]
    emb["Embed worker<br/>embed, publish"]
  end
  folder[(Watched folder)] --> maint
  maint -- tasks --> redis[(Redis<br/>queues, caches, limits)]
  redis --> ing & emb
  api & maint & ing & emb --> pg[(PostgreSQL + pgvector<br/>source of truth)]
  api --> models["Embedder, reranker, LLM<br/>fakes by default"]
  emb --> models
```

All parts are one Go binary started in different modes, so questions and ingestion scale separately.

### A document comes in

```mermaid
flowchart LR
  a[Upload or folder] --> b[Check type and size, scan] --> c[Parse in a child process] --> d[Split into chunks] --> e[Embed] --> f["Publish in one transaction:<br/>old version out, new version in"]
  b & c & d & e -. error .-> r[Retry this stage, then FAILED]
```

Each stage saves its result, moves the state and writes the next task to the outbox in one transaction. A worker that is killed leaves either the whole step or nothing.

### A question is answered

```mermaid
flowchart TB
  q[Question + verified identity] --> a1["Check 1: which documents may this person read?"]
  a1 --> v[Vector search] & k[Keyword search]
  v & k -- IDs and scores only --> f[Fuse the two rankings]
  f --> a2["Check 2: load text, only if still readable"] --> r[Rerank] --> g{Enough evidence?}
  g -- no --> n[Say so. The model is not called]
  g -- yes --> a3["Check 3: check access again"] --> m[Model] --> c[Remove invented citations and secrets] --> o[Streamed answer with sources]
```

Both searches read the same database snapshot, so they never mix two versions of a document.

### Database design

```mermaid
erDiagram
  tenants ||--o{ users : has
  tenants ||--o{ sources : has
  users }o--o{ groups : "group_members"
  sources ||--o{ documents : provides
  acl_sets ||--o{ documents : protects
  documents ||--o{ document_versions : has
  document_versions ||--o{ chunks : "split into"
  chunks ||--o{ chunk_embeddings : "one per generation"
  index_generations ||--o{ chunk_embeddings : groups
  index_generations ||--o{ search_entries : "one partition each"
  chunks ||--o{ search_entries : "searchable now"
  users ||--o{ conversations : owns
  conversations ||--o{ messages : contains
  messages ||--o{ feedback : receives
```

| Store | Holds | If it is lost |
|---|---|---|
| PostgreSQL | documents, permissions, vectors, keyword index, conversations, outbox | restore from backup |
| Redis | queues, question vectors (1 h), answers (60 s), rate limits | nothing is lost: work is sent again from PostgreSQL |
| Blob volume | original files | restore from backup |

Every tenant table has row-level security. The application's database role cannot switch it off.

## Performance benchmarks and results

Measured on one Windows laptop (16 logical CPUs, about 16 GB RAM) that also ran the load generator. **Embedding, reranking and the answer model were fakes**, so a real model's time comes on top. Commands, dataset and discarded runs are in [docs/RESULTS.md](docs/RESULTS.md).

### Before and after: common words in keyword search

Same load for both versions: 50 questions per second for one minute, 301,258 chunks, two runs each.

| Metric | Before | After |
|---|---|---|
| Failed questions | 65% and 23% | **0 and 0** |
| Time to first text, p50 | 2,317 and 2,205 ms | **78 and 70 ms** |
| Time to first text, p95 | 2,635 and 2,322 ms | **199 and 224 ms** |
| Time to first text, p99 | 3,008 and 2,797 ms | **310 and 640 ms** |

**Problem:** one word was in 88% of the test chunks, so PostgreSQL ranked most of the index for a single question. **Fix:** [trade-off 4](#4-leave-very-common-words-out-of-keyword-search).

**Tried and not kept:** 40 database connections instead of 20. The p95 was 846 and 819 ms, so it brought no benefit.

### Sustained load

30,000 questions in 10 minutes at 50 per second, 200,458 chunks, no errors.

| Metric | p50 | p95 | p99 |
|---|---|---|---|
| First text | 50 ms | 125 ms | 217 ms |
| Whole answer | 67 ms | 151 ms | 261 ms |
| Both searches in parallel | 24 ms | 95 ms | 182 ms |

### Ingestion

| Metric | Result |
|---|---|
| Without questions | 821 documents per minute (40 chunks each) |
| Alongside 50 questions per second | the median answer time did not change up to 300 documents per minute, and was five times higher at 600 |

### Correctness

| Promise | Evidence |
|---|---|
| No restricted text is shown | 0 leaks in 150 evaluation questions with each search method, and in 47 questions asked right after access was removed |
| Updates never show zero or two versions | 268 reads during 11 updates, each saw exactly one version |
| A crash loses and repeats nothing | workers killed at 10 points, all recovered, no duplicates |
| No answer without evidence | none of the 12 unanswerable and 13 restricted questions was answered |

### Known limits

- Real embedding and reranking models have not been evaluated yet. With the fakes, only 7 of 56 paraphrased questions were answered correctly, because the fakes compare words and not meaning.
- The real Claude API has never been called from this project.
- 50 questions per second is close to what this laptop can do. When other programs kept the CPU busy, questions failed at that rate.
- The malware scanner recognises only the EICAR test file.


## Design trade-offs

### 1. Check permissions three times, not once

**Decision:** check in the search, again when text is loaded, and again just before the prompt.
**Why:** access can be removed while a question is running. Permissions copied into the index can be late; the document row cannot.
**Cost:** two more queries for each question.

### 2. One PostgreSQL instead of a separate vector database

**Decision:** documents, vectors, keywords and the outbox share one database.
**Why:** publishing a version, removing the old one and changing permissions are each one transaction. With two databases, a crash between them leaves a deleted document searchable.
**Cost:** search and writes compete for the same CPU and disk. The ingestion table above shows where that starts to hurt.

### 3. Two vector search plans

**Decision:** exact search for people who can read few chunks, HNSW for the rest.
**Why:** HNSW filters after it searches. In a test, a person who could read 30 matching chunks got 8 of them, without an error.
**Cost:** a count of readable chunks, remembered for a minute, and two plans to test.

### 4. Leave very common words out of keyword search

**Decision:** drop a question's most common words when together they match more than 10,000 chunks. The rarest word always stays.
**Why:** PostgreSQL ranks every matching chunk. A word that is in most chunks makes it rank most of the index and says little about the answer.
**Cost:** a question made only of common words finds less by keyword. Vector search still uses the whole question.

### 5. Outbox in PostgreSQL, delivery through Redis

**Decision:** a change and the task it causes are saved in one transaction. A relay then sends the task to Redis.
**Why:** otherwise a crash between "saved" and "queued" loses work. Redis can be emptied at any time.
**Cost:** one more step, and a task can arrive twice, so every handler must be safe to repeat.

### 6. Keep only the current version in the index

**Decision:** publishing deletes the old version's rows and inserts the new ones in one transaction.
**Why:** a reader sees exactly one version, and there is no "is current" filter that a query could forget.
**Cost:** more dead rows for PostgreSQL to clean up after bulk updates.

### 7. Check a cached answer when it is read

**Decision:** before a cached answer is used, access to every source and its version is checked again.
**Why:** invalidation messages can be lost, and a lost message must not become a leak.
**Cost:** a cache hit still needs a database query.

### 8. A new embedding model means a new index

**Decision:** fill a second index in the background, then switch with one row.
**Why:** vectors from two models cannot be compared. Switching back is just as quick.
**Cost:** twice the index space during the change, and every update is written twice.

### 9. Say "not found" without calling the model

**Decision:** weak evidence ends in "not found" or a request for clarification.
**Why:** a model that is given weak evidence tends to answer anyway. It also saves the most expensive step.
**Cost:** some questions with an answer are turned away. The thresholds decide how many.

### 10. The model gets no tools

**Decision:** the model receives text and returns text. Documents are passed as JSON between random markers.
**Why:** instructions hidden in a document then have nothing to control. The tests use a fake model that obeys every injected instruction.
**Cost:** the system cannot look something up halfway through an answer.

[docs/DESIGN.md](docs/DESIGN.md) has the full design, the capacity estimate, the threats and the rejected alternatives.

## Features and technology

- **Questions:** streamed answers with numbered sources, follow-up questions, conversation history, feedback
- **Documents:** upload or watched folder; Markdown, HTML, PDF, Word and text; new versions, permission changes and deletion
- **Search:** vector and keyword search, fused and reranked, filtered by permission
- **Operations:** retries, a list of failed documents, automatic repair of the index, switching to a new embedding model without downtime

| Part | Technology |
|---|---|
| Language and HTTP | Go 1.27, Echo |
| Database and search | PostgreSQL 18, pgvector, PostgreSQL full-text search |
| Queues, caches, limits | Redis 8, Asynq |
| Models | deterministic fakes by default; optional local models through Text Embeddings Inference; optional Claude API |
| Identity | Clerk, or a local token issuer that refuses to start in production |
| Monitoring | OpenTelemetry, Jaeger, Prometheus |
| Tests | Go test, Testcontainers |

## API

Every `/api/v1` route needs a bearer token. The tenant and the user come only from that token.

| Route | Purpose |
|---|---|
| `POST /api/v1/questions` | ask; the answer is streamed as server-sent events |
| `GET /api/v1/conversations`, `GET /api/v1/conversations/:id` | own conversations |
| `POST /api/v1/messages/:id/feedback` | rate an answer |
| `POST /api/v1/documents`, `GET /api/v1/documents`, `GET /api/v1/documents/:id` | upload, list, status |
| `PUT /api/v1/documents/:id/content`, `PUT /api/v1/documents/:id/acl` | new version, new permissions |
| `GET /api/v1/documents/:id/versions/:version/file` | open the original file |
| `DELETE /api/v1/documents/:id` | delete |
| `GET /api/v1/admin/failures`, `POST /api/v1/admin/failures/:id/retry` | failed documents |
| `PUT`, `DELETE /api/v1/admin/groups/:id/members/:user` | group membership |
| `GET /livez`, `GET /readyz`, `GET /docs` | health and documentation |

A streamed answer sends these events: `meta`, `token`, `citation`, then `done` or `error`.

## Testing and load testing

| Suite | What it does |
|---|---|
| Unit and integration | real PostgreSQL and Redis in containers, with the race detector |
| Rules | tests named `TestR1_` to `TestR8_`, one group for each promise |
| Failure | kills workers at every stage, removes access during questions, sends hostile documents, breaks each dependency |
| Evaluation | 150 questions asked as different people: recall, ranking, latency and leaks |

Load test phases:

| Phase | Load | Status |
|---|---|---|
| Fill | 4,800 documents through the normal pipeline | measured |
| Before and after | 50 questions per second for 1 minute, three versions, two runs each | measured |
| Sustained | 50 questions per second for 10 minutes | measured |
| Mixed | 50 questions per second with 0 to unlimited ingestion | measured |
| Steps to the limit | 10, 25, 50, 75, 100 and 150 questions per second | not finished |

## Security

- Three permission checks, and row-level security as a second barrier between tenants
- "Restricted" and "does not exist" look the same to the user
- Uploaded files are checked by content and parsed in a separate process
- API keys, private keys, card numbers and national ID numbers are removed from answers; prompts and document text are never logged
- Containers run read-only and without extra privileges

## Monitoring

Every question has a trace that covers the request, both searches and reranking. The time of the model is a metric. Prometheus alerts cover a stuck outbox, failed documents, slow ingestion, index drift, a folder that stopped syncing, API errors, degraded answers and a rate limiter without Redis. Each alert has a section in [docs/RUNBOOK.md](docs/RUNBOOK.md).

## Project structure

```text
apps/backend/
  cmd/rag/        one binary: api, workers, migrate, eval, load, demo
  internal/
    handler/      HTTP
    service/      business rules: ingestion, search, answers, repair
    repository/   SQL
    database/     connections and migrations
    lib/          auth, cache, chunking, parsing, models, queue, telemetry
deploy/           Prometheus rules
docs/             design, results, runbook, progress
```

## Development

`task --list` shows everything. The important ones, from `apps/backend`:

| Command | Does |
|---|---|
| `task check` | format, vet, lint, build, unit tests, vulnerability scan |
| `task test:race` | all tests with the race detector, against real PostgreSQL and Redis |
| `task test:failure` | kills workers at every stage, removes access during questions, attacks with documents, breaks each dependency |
| `task eval` | recall, MRR, latency and leaks for four search methods |
| `task load:fill`, `task load:ask` | load tests |

Operation is described in [docs/RUNBOOK.md](docs/RUNBOOK.md).

## Credits

The architecture started from three diagrams by Akshay Shinde (@ConsciousRide). They are not included here, and all diagrams in this repository are my own. The service structure started from [go-boilerplate](LICENSE-go-boilerplate); the problems fixed in it are listed in [docs/PROGRESS.md](docs/PROGRESS.md).
