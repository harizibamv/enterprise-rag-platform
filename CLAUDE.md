# Enterprise RAG Platform

Permission-aware question answering over internal documents, in Go. The spec is `PROMPT.md`, the design is `docs/DESIGN.md`, and current status is `docs/PROGRESS.md` (from milestone 1). When the diagrams and `PROMPT.md` conflict, `PROMPT.md` wins.

**Status:** design approved 2026-12-28. Milestones are built in order; see `docs/PROGRESS.md`.

## Commands

Run from `apps/backend`.

| Command | Does |
|---|---|
| `task up` / `task down` | Start or stop the Compose stack |
| `task check` | gofmt, vet, lint, build, unit tests, govulncheck, in parallel |
| `task test:integration` | Testcontainers: real PostgreSQL and Redis |
| `task test:race` | Race detector over unit and integration tests |
| `task test:linux` | Unit tests on Linux, including the SIGTERM test |

`task test:failure` runs the failure suite, `task eval` measures retrieval, `task load:fill` and `task load:ask` are the load tests, and `task demo` shows the main promises on the running stack.

## Layout

- `apps/backend/cmd/rag`: one binary with modes `api`, `worker --role=ingest|embed|maintenance`, `migrate`, `parse`, `eval`
- `apps/backend/internal/`: `config database errs handler middleware model repository router server service sqlerr validation lib testing`
- Handlers stay thin, services hold business rules, repositories hold SQL.

## Rules that must always hold

Each has tests named `TestR<n>_*`. Never delete, skip or weaken one, and never add a sleep to make one pass.

- **R1.** A chunk the user may not read never reaches the reranker, prompt, cache, trace, log or answer.
- **R2.** Every citation refers to a chunk that was in the context. Invented ones are removed and counted.
- **R3.** Deleting a document removes it from every index and cache; reconciliation detects and repairs differences.
- **R4.** During an update, either the old or the new version is searchable: never neither, never both.
- **R5.** Processing the same document version twice creates no duplicates.
- **R6.** Text inside a document cannot change instructions, permissions or tools.
- **R7.** With no adequate evidence, the answer says so.
- **R8.** Vectors from different embedding models are never compared; a model change uses a new index and an atomic switch.

## Easy to break

- Retrievers return IDs and scores only. Text is loaded by the one authorised query that joins `documents`.
- Keyword search must go through its `SECURITY DEFINER` function. With row-level security, a direct query ignores the GIN index.
- Narrow-access users need exact vector search. HNSW silently returns too few rows.
- Conversation history can contain text the user has lost access to. Re-check it before use and before display.
- "Restricted" and "not found" must be indistinguishable to the user.
- An empty source listing is a fault, not a mass deletion.

## Conventions

- `tenant_id` and `user_id` come from the verified identity, never the request. Row-level security is the second barrier.
- PostgreSQL is the source of truth; Redis data can be lost. A state change that triggers work uses the outbox. Handlers are idempotent.
- PostgreSQL, Redis and the host have different clocks. Never compare a time from one with a time from another.
- Every network call has a timeout. Every queue, pool, retry and payload has a limit.
- Pass `context.Context`. Inject clock, IDs and randomness.
- Money is integer paise. Times are UTC. Lists use keyset pagination.
- Logs carry `trace_id`, `tenant_id` and the main entity ID. Never log secrets, tokens, prompts, document text or personal data.
- Config prefix is `RAG_`, nested with `__`, for example `RAG_DATABASE__HOST`.
- Look up library docs before using an API. Pin versions.

## Boundaries

- Never call the real Anthropic API without telling the user first. Tests, load tests and the demo use fakes.
- Never present a design target or extrapolation as a measurement. Measurements go in `docs/RESULTS.md` with hardware, dataset, command and duration.
- Compose project `enterprise-rag-platform`, host ports 18600 to 18699, under 6 GB in total. Stop only containers you started.
- Commit locally after each milestone. Do not push. Never stage files outside this folder.
- Do not commit `docs/architecture/*.jpg` (work of Akshay Shinde, @ConsciousRide). Do not use any real delivery company's name or branding.
