# Progress

| Milestone | State |
|---|---|
| 1. Foundation | done, 2026-12-29 |
| 2. Ingestion | not started |
| 3. Retrieval | not started |
| 4. Answers | not started |
| 5. Freshness and safety | not started |
| 6. Proof | not started |

## Rules and their tests

| Rule | Tests so far | Still missing |
|---|---|---|
| R1 | `TestR1_RowLevelSecurityIsolatesTenants`, `TestR1_EveryTenantTableHasRowLevelSecurity`, `TestR1_KeywordFunctionNeedsATenant`, `TestR1_RestrictedAndMissingDocumentsLookTheSame` | reranker, prompt, cache, trace, answer |
| R5 | `TestR5_ParallelUploadsWithOneKeyCreateOneDocument` | processing a version twice |
| R2, R3, R4, R6, R7, R8 | none | everything |

## Boilerplate problems fixed

| # | Problem | Regression test |
|---|---|---|
| 1 | shared request value | `TestParallelRequestsDoNotShareState` (with `-race`) |
| 2 | pool limits ignored | `TestPoolConfigAppliesLimits` |
| 3 | SIGTERM ignored | `TestSIGTERMStartsShutdown` (Linux) |
| 4 | stores closed before work drained | `TestShutdownRunsEveryStepInOrder`, `TestHTTPDrainsRequestsInProgress` |
| 5 | API always ran the workers | separate modes in `cmd/rag`; no test |
| 6 | limiter per process and address | `TestRateLimitIsSharedAndPerUser`, `TestFallbackIsStricterNotUnlimited` |
| 7 | Redis URL used as an address | `TestRedisAddressMustBeHostPort` |
| 8 | migrations at start-up | `rag migrate` is a separate step; `TestMigrateTwiceIsANoOp` |
| 9 | liveness mixed with readiness | `TestHealthSeparatesLivenessAndReadiness` |
| 10 | bind errors could panic | `TestBindAndValidateNeverPanics` |
| 11 | `WriteTimeout` cuts streams | milestone 4, with streaming |
| 12 | New Relic only | OpenTelemetry and Prometheus; `TestSpansReachTheCollectorPath` |

Of the ten further findings in `DESIGN.md` section 12, the documentation page (10) is still open.

## Changes from the design

- Outbox messages have a random key that is used as the task ID. The design used the outbox number, which restarts when a database is recreated; Redis then rejected new work as a repeat. A test found this.
- The database computes how long a retry must wait, because the container and host clocks were 0.4 s apart here.
- Row-level security is enabled but not forced. The application role does not own the tables, so it is always subject to it.
- The active index generation is global, not per tenant.
- People who upload or change permissions must keep access themselves. Otherwise a document could exist that nobody can manage.
- A new user is created on their first request, with internal clearance and no groups.
