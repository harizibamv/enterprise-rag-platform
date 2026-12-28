# Build prompt: Enterprise RAG Platform

You are the lead engineer for this project. Build a production-grade Go service in this folder, from design through to a tested, load-tested and documented system. I will use it as a portfolio project and later as one component of a larger food-delivery platform, so correctness and honest evidence matter more than the number of features.

## 1. What we are building

A question-answering platform over internal documents. It ingests documents, respects who may read each one, retrieves with keyword and vector search, and answers with checked citations. When the evidence is not there, it says so.

**First use case: operations knowledge.** Support, city operations, legal and finance staff ask about refund policies, restaurant contracts, food-safety procedures and partner payouts. A support agent must never see, or learn of the existence of, a confidential contract. Generate a realistic synthetic document set.

**Where it fits:** the larger platform is a food-delivery system of Swiggy's size (customers, restaurants, delivery partners, internal teams). This project must run and be useful on its own. Other parts of that platform do not exist yet: put each one behind a small Go interface with a local fake. Do not use Swiggy's name or branding in code, data or docs.

## 2. Read these first

1. **The architecture diagrams** in `docs/architecture/` (3 images). They are the main specification. Read every image. These three images are very dense (about 4000 pixels per side), and the text is unreadable when they are scaled down. Crop each one into overlapping tiles in a temporary directory and read the tiles.
2. **The boilerplate:** https://github.com/sriniously/go-boilerplate (reviewed at commit `ff3656a`). Clone it to a temporary directory outside this project and read all of `apps/backend`.

What each diagram covers:
- `1.jpg`: ingestion and indexing: connectors, parsing, chunking, embeddings, storage, lifecycle, and deletion and permission changes
- `2.jpg`: online path: query understanding, permission filters, hybrid retrieval, fusion, reranking, context, generation, citations and fallbacks
- `3.jpg`: multi-tenancy, access control, trust boundaries, prompt injection, freshness, scaling, evaluation and tracing

The diagrams are vendor-neutral, and their numbers are illustrations. When a diagram conflicts with this prompt, follow this prompt and record the difference in the design document.

## 3. Scale targets

These are my planning assumptions, not published figures from any company. Design for them, and correct me if the arithmetic is wrong.

- 5 million documents and about 50 million chunks.
- 50,000 staff and support agents, with a peak of 200 questions/s.
- Retrieval including fusion: p95 under 300 ms. First answer token: p95 under 2 seconds, depending on the provider.
- 100,000 document changes/day, searchable within 5 minutes at p95.
- A permission removal takes effect for new questions within 60 seconds.

**Two kinds of numbers, never mixed:**
- **Design target:** what the architecture should reach on a real cluster, supported by capacity arithmetic in the design document.
- **Measured result:** what a load test on this laptop actually produced, with hardware, dataset, command and duration.

Never present a design target or an extrapolation as a measurement. "Handles millions of users" may only appear as a design goal with the arithmetic beside it.

## 4. Scope

**Build these:**
- Two connectors: file upload and a watched folder or S3 bucket, with change and deletion detection. Support Markdown, HTML, DOCX and PDF with a text layer.
- An ingestion pipeline with the lifecycle states from diagram 1, retries, a dead-letter queue and deterministic chunk IDs. The old version stays searchable until the new one is ready.
- Structure-aware chunking with section, page and offset metadata. Compare at least two strategies using the evaluation set.
- Permission filters compiled from the user's identity and pushed into both retrievers, with a second check before the prompt.
- Parallel keyword and vector retrieval, reciprocal rank fusion, and a reranker behind an interface.
- A context builder with a token budget and citation map, streaming answers over SSE, and citation validation.
- The fallbacks from diagram 2, including answers that do not reveal that a restricted document exists.
- Conversation follow-ups, feedback capture and safe caching with tenant and permission scope in the key.
- Offline evaluation of retrieval and generation, measured separately, and run in CI with the fake model.

**Do not build these:**
- OCR, SharePoint, Google Drive and Slack connectors. Define the connector interface and document how they would fit.
- OpenSearch or a dedicated vector database at first. Start with PostgreSQL full-text search and pgvector, and state the limits. PostgreSQL's built-in ranking is not BM25, so describe it accurately.
- A frontend. Use the API, the OpenAPI page and a scripted demo.
- Kubernetes clusters, Terraform or multi-region deployment. Describe the production topology in the design document.

## 5. Rules that must always hold

Each rule needs at least one automated test that fails if the rule is broken. Name the test after the rule ID.

- **R1.** A chunk that the user may not read never reaches the reranker, prompt, cache, trace, log or answer.
- **R2.** Every citation in an answer refers to a chunk that was in the context. Invented citations are removed and counted.
- **R3.** Deleting a document removes it from every index and cache, and a reconciliation job detects and repairs differences.
- **R4.** While a document is being updated, either the old or the new version is searchable: never neither, and never both mixed.
- **R5.** Processing the same document version twice creates no duplicates.
- **R6.** Text inside a document cannot change the system's instructions, permissions or tools.
- **R7.** With no adequate evidence, the answer says so.
- **R8.** Vectors from different embedding models are never compared; changing models uses a new index and an atomic switch.

## 6. Technical foundation

**Follow the boilerplate's structure and style:** `cmd/`, `internal/{config,database,errs,handler,middleware,model,repository,router,server,service,sqlerr,validation,lib,testing}`, Echo, pgx with hand-written SQL, tern migrations, koanf, zerolog, Asynq, testify and Testcontainers. Handlers stay thin, services hold the business rules, repositories hold the SQL. Bring over the backend only, in `apps/backend`. Rename the module, binary, service name and environment prefix (`RAG_`). Leave out email code unless the project needs it, and keep the MIT licence notice.

**Fix these problems in the boilerplate first.** I found them by reading the code at the commit above. Check each one, fix it, and add a regression test where one makes sense:
1. `handler.Handle` receives one `req` pointer when the route is registered and binds every request into it. Concurrent requests race, and omitted fields can keep a previous user's values. Allocate a new request object for each request, and prove it with a parallel test.
2. `MaxOpenConns`, `MaxIdleConns`, `ConnMaxLifetime` and `ConnMaxIdleTime` are read from config but never applied to `pgxpool`.
3. `main.go` handles only `os.Interrupt`. Handle SIGTERM too, or containers will be killed without draining.
4. `Shutdown` closes the database before it stops the job workers. Stop taking work, drain it, then close the stores.
5. `server.New` always starts the Asynq worker, so API and workers cannot scale separately. Create separate commands or modes for the API, each worker type and migrations.
6. The rate limiter is in memory, per process, at 20 requests/s per IP. Replace it with a Redis limiter keyed by tenant and user, and decide what happens when Redis is down.
7. `.env.sample` sets the Redis address to `redis://localhost:6379`, but the code passes it to `redis.Options.Addr`, which expects `host:port`.
8. Migrations run on application start in every non-local environment. Make them a separate step.
9. `/status` mixes liveness with readiness. Split them, so a slow database does not restart healthy processes.
10. `BindAndValidate` splits the bind error text and indexes into it, which can panic. Use typed errors.
11. The 30-second `WriteTimeout` cuts off long streaming responses. Handle this wherever you stream.
12. New Relic is the only telemetry. Use OpenTelemetry traces and Prometheus metrics as the default, with no paid account required.

**Defaults, unless the design document gives a better reason:**
- PostgreSQL is the source of truth. Redis holds only data that can be lost and rebuilt.
- Asynq delivers at least once, and enqueueing is not part of a database transaction. Use a transactional outbox when a state change must trigger work, and make every handler idempotent.
- Authentication sits behind an interface: Clerk as in the boilerplate, plus a local issuer for development and tests. The local issuer must refuse to start in production.
- `tenant_id` and `user_id` come from the verified identity, never from the request body. Every query is scoped by tenant, with PostgreSQL row-level security as a second barrier.
- Every table that grows gets an index plan, a retention rule and, where justified, partitioning. Lists use keyset pagination.
- Every network call has a timeout, and every queue, pool, retry and payload has a limit.
- Pass `context.Context` everywhere. Inject the clock, ID generator and randomness so failures can be tested without sleeping.
- Money is stored as integer paise. Times are stored in UTC.
- Logs are structured and carry `trace_id`, `tenant_id` and the main entity ID. Never log secrets, tokens, raw prompts or personal data.

**LLM access** goes through one provider interface with two implementations:
- a **deterministic fake** with scripted replies, delays, errors and token counts, used by all automated tests, load tests and the default demo
- a **real provider** using the official Anthropic Go SDK, enabled only when `ANTHROPIC_API_KEY` is set. Take the model name from config, defaulting to `claude-opus-5-6`, and check the current docs for model names and API details.

Never call the real API without telling me first, and always apply a per-run token and cost cap. Model output is untrusted input: validate it before use.

**Embeddings** use a separate interface, because the Anthropic API does not provide an embedding model (check that this is still true). Provide a deterministic fake for tests and one real option that runs locally for free. Store the model name, version and dimensions with every vector, and never compare vectors from different models.

**Do not trust memory for library APIs.** Look up current documentation (Context7 if it is available, otherwise the official docs), use current stable versions and pin them. Upgrade boilerplate dependencies that have known vulnerabilities.

## 7. My environment

- Windows 11, 16 logical CPUs, about 16 GB RAM. Docker Desktop is installed but may not be running. WSL2 has Ubuntu 24.04.
- Go, Task, tern and k6 were not on my PATH when I last checked. Check again. If something is missing, give me the exact install command and wait for my approval before installing it.
- Keep the whole Docker Compose stack under about 6 GB of memory by setting container limits.
- I may work on several of these projects on the same machine. Use the Compose project name `enterprise-rag-platform`, and host ports from 18600 to 18699 only. Stop only the containers and processes that you started.
- Everything must run locally with no cloud account.

## 8. How to work

**Phase 0: Check.** Verify the tools, read the diagrams and read the boilerplate. If `git rev-parse --show-toplevel` is not this folder, run `git init` here so that the project has its own repository. Never stage files from outside this folder. Add `docs/architecture/*.jpg` to `.gitignore`: those images are the work of Akshay Shinde (@ConsciousRide), so credit the source in the README and draw your own diagrams in Mermaid.

**Phase 1: Design, then stop.** Write `docs/DESIGN.md` containing:
- requirements, non-goals and the capacity arithmetic
- a component diagram and a sequence diagram for the main flow, in Mermaid
- the data model with keys, indexes and retention
- the API and event contracts
- a table of failures: what breaks, how it is detected, what the system does, what the user sees
- the trust boundaries and main threats
- a coverage table: every panel of every diagram marked **build**, **simplify** or **skip**, with a reason
- the main decisions, each with the alternative you rejected
- the milestone plan

Also write a short `CLAUDE.md` with the commands, the layout, the rules from section 5 and the conventions from section 6, so later sessions keep to them. Then give me a summary with your three riskiest decisions and any real questions, and **wait for my approval**. This prompt already settles the requirements, so do not run a long question-and-answer round first.

**Phase 2 onward: Build in the milestones below.** After I approve the design, continue through the milestones without stopping to ask whether to go on. For each one: write the tests for its rules, implement it, run the full checks, commit locally with a clear message, and update `docs/PROGRESS.md`. Ask me only when a decision is mine to make, costs money, or changes the approved scope. Do not push to a remote.

1. **Foundation:** corrected boilerplate, tenants, groups, permissions, upload and object storage.
2. **Ingestion:** parsing, chunking, embedding, lifecycle, retries and dead letters.
3. **Retrieval:** filters, hybrid search, fusion, reranking and the evaluation set.
4. **Answers:** context builder, streaming, citations, fallbacks and follow-ups.
5. **Freshness and safety:** updates, deletion, permission changes, reconciliation, injection defences and caching.
6. **Proof:** failure tests, load tests, evaluation report, runbook, README and demo.

**Checks for every milestone:** `gofmt`, `go vet`, `golangci-lint`, `go build ./...`, unit tests, integration tests against real PostgreSQL and Redis through Testcontainers, the race detector (run it in a Linux container or WSL if cgo is a problem on Windows), and `govulncheck`. Run independent checks in parallel.

If a test fails, find the cause. Never delete, skip or weaken a test, or add a sleep, to make it pass. If you cannot finish something, say so in `docs/PROGRESS.md`; do not leave a stub that looks finished.

## 9. Proof that it works

**Failure tests** (automated, run with one command):
- Kill ingestion workers at every stage, and compare the final index with the source documents.
- Remove a user's permission while their questions are running.
- Documents containing prompt injection, fake citations and instructions to reveal other files.
- Failure of the embedding service, reranker and model, each separately, with the documented fallback.
- A bulk re-index during live questions, with question latency compared before and during.

**Load tests** (k6 or a Go load generator, scripts committed):
- Index at least 200,000 chunks at 384 dimensions.
- 50 questions/s for 10 minutes with the fake model. Report latency for each stage, not only the total.
- Ingestion throughput in documents per minute, and the point where it slows questions down.
- Recall@10, MRR and latency for keyword only, vector only, hybrid, and hybrid with reranking.

Use the fake providers for load tests so they cost nothing. If a local target is missed, report the real number, profile the bottleneck, fix what is reasonable and explain the rest.

## 10. Done means

- [ ] `docker compose up` plus one documented command gives a working system from a clean clone.
- [ ] Every rule in section 5 has a passing test, listed by ID in `docs/PROGRESS.md`.
- [ ] The failure and load tests have been run, with real output saved in `docs/RESULTS.md`.
- [ ] The OpenAPI page matches the routes, and a test checks this.
- [ ] CI configuration runs the checks from section 8.
- [ ] `docs/RUNBOOK.md` covers the main alerts, how to diagnose them and how to recover.
- [ ] The README has the problem, a diagram, a quick start, the main design decisions, measured results and known limits.
- [ ] One script runs this demo: ask the same question as a support agent and as a lawyer and get different, correctly cited answers; update a policy and see the answer change; revoke access and see it disappear; ask something unknown and get an honest reply.

Finish with a short report: what works, the measured numbers, what is simplified compared with the diagrams, and what you would do next for real production use.

Start with Phase 0 now.
