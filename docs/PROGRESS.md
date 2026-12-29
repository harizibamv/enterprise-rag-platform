# Progress

| Milestone | State |
|---|---|
| 1. Foundation | done, 2026-12-29 |
| 2. Ingestion | done, 2026-12-29 |
| 3. Retrieval | built and tested with the fake models, 2026-12-29; evaluation with the real local models still open |
| 4. Answers | built and tested with the fake model, 2026-12-29; no call to the real Claude API has been made |
| 5. Freshness and safety | not started |
| 6. Proof | not started |

## Rules and their tests

| Rule | Tests so far | Still missing |
|---|---|---|
| R1 | `TestR1_RowLevelSecurityIsolatesTenants`, `TestR1_EveryTenantTableHasRowLevelSecurity`, `TestR1_KeywordFunctionNeedsATenant`, `TestR1_RestrictedAndMissingDocumentsLookTheSame`, `TestR1_EvaluationHasNoLeaksAndKeepsQuality`, `TestR1_HistoryIsCheckedAgain` | cache |
| R1 (sources) | `TestR1_BrokenPermissionFileHidesDocuments` | |
| R5 | `TestR5_ParallelUploadsWithOneKeyCreateOneDocument`, `TestR5_EveryTaskTwiceAndConcurrently`, `TestR5_WorkerKilledAtEveryStageRecovers` | |
| R2 | `TestR2_FilterDropsInventedMarkersAtEverySplit`, `TestR2_InventedCitationsNeverReachTheReader`, `TestR2_R7_AnswerEvaluation` | |
| R6 | `TestR6_DocumentsCannotCloseTheEvidenceBlock` | a hijacked model |
| R7 | `TestR7_NoEvidenceIsSaidTheSameWayForRestrictedAndMissing`, `TestR2_R7_AnswerEvaluation` | |
| R8 | `TestR8_*` | switch during live questions |
| R3, R4 | none | everything |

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
| 11 | `WriteTimeout` cuts streams | `TestStreamOutlivesTheWriteTimeout` |
| 12 | New Relic only | OpenTelemetry and Prometheus; `TestSpansReachTheCollectorPath` |

Of the ten further findings in `DESIGN.md` section 12, the documentation page (10) was the last one fixed: `TestOpenAPIMatchesTheRoutes`.

## Changes from the design

- Outbox messages have a random key that is used as the task ID. The design used the outbox number, which restarts when a database is recreated; Redis then rejected new work as a repeat. A test found this.
- The database computes how long a retry must wait, because the container and host clocks were 0.4 s apart here.
- Row-level security is enabled but not forced. The application role does not own the tables, so it is always subject to it.
- The active index generation is global, not per tenant.
- People who upload or change permissions must keep access themselves. Otherwise a document could exist that nobody can manage.
- Index generations are managed from the command line with the owner's credentials, not through the API. The API's database role cannot create partitions, and should not be able to.
- The corpus has 137 documents and 150 questions.
- A folder listing stops deletions when every known document is missing, or when more than 3 and more than 30% are missing.
- A document whose permission file breaks is removed from the index until the file is repaired.
- A new user is created on their first request, with internal clearance and no groups.

- Refusal fallbacks of the Claude API are off. The cost cap assumes the price of one model, so a refusal returns the sources without a written answer.
- History that contains earlier answers is never sent to an outside model, because those answers can quote confidential passages.

## Evaluation with the fake models

These figures catch regressions. They say nothing about real semantic search or a real model. 150 questions, 137 documents, 2026-12-29.

| Chunking | Method | recall@10 | MRR |
|---|---|---|---|
| structure-v1 | keyword | 0.880 | 0.801 |
| structure-v1 | vector | 0.872 | 0.717 |
| structure-v1 | hybrid | 0.888 | 0.794 |
| structure-v1 | hybrid, reranked | 0.888 | 0.789 |
| fixed-v1 | keyword | 0.912 | 0.799 |
| fixed-v1 | vector | 0.880 | 0.756 |
| fixed-v1 | hybrid | 0.928 | 0.815 |
| fixed-v1 | hybrid, reranked | 0.952 | 0.871 |

No restricted passage was returned in any run. On this corpus the simpler fixed chunking scored higher with the fakes. The default stays structure-v1 until the real models have been measured.

Answers with the extractive fake model: exact codes 12 of 12 correct, direct questions 41 of 53, follow-ups 3 of 4, paraphrases 7 of 56. None of the 12 unanswerable and 13 restricted questions got an answer. Paraphrases mostly end in "not found", because the fakes compare words and not meaning.

## Known limits

- The confidence thresholds for word coverage were chosen by looking at the same questions that measure them. The cross-encoder thresholds are guesses until that model has been run.
- `TestOutboxDeliversAfterRedisRecovers` failed once on 2026-12-29 on a heavily loaded machine, and milestone 2 was committed before that was noticed. It has passed in every run since. The error text was not kept, so the cause is unknown.

- The malware scanner recognises only the EICAR test file. Production needs a real engine behind `guard.Scanner`.
- The parsers were tested on files written by this project and by a fuzzer, not on files from Word or other PDF software.
- The chunker estimates tokens. The estimate has not been compared with the real tokenizer yet.
- Integration tests are slow when the machine is busy: under the race detector the crash test took 187 to 231 s, against 36 s without it.
