# Runbook

One section per alert in `deploy/prometheus/alerts.yml`, then general recovery. Commands run from `apps/backend`. `dc` stands for `docker compose -f ../../compose.yaml`.

## First look

| Question | Where |
|---|---|
| Is it up? | `curl localhost:18600/readyz`: PostgreSQL down gives 503, Redis down gives 200 with `degraded` |
| What is failing? | Prometheus, `localhost:18620/alerts` |
| What happened to one request? | Every error reply and log line has a `trace_id`. Search for it in Jaeger, `localhost:18621`, and in `dc logs` |
| Why did a question get this answer? | `SELECT detail FROM retrieval_traces WHERE trace_id = '...'`: chunk IDs, ranks, scores, stage times and dropped candidates, never text |

`psql`: `dc exec postgres psql -U rag_owner -d rag`. This role bypasses tenant isolation, so use it for diagnosis only and never paste document text into tickets.

## Outbox stuck

**Means:** committed work does not reach the queue. New documents and permission changes wait; questions still work, and permission checks do not depend on the queue.

1. `dc ps worker-maintenance redis`. The relay runs in `worker-maintenance`.
2. `dc logs --since 10m worker-maintenance`. Connection errors point to Redis. "OOM command not allowed" means that Redis is full.
3. Restart the failed service. The relay continues on its own, and repeated delivery is harmless.
4. Redis lost its data: nothing to restore. The sweep restarts unfinished versions after `RAG_INGEST__SWEEP_AFTER` (5 minutes).

**Recovered when** `rag_outbox_oldest_seconds` is below 5.

## Dead letters

**Means:** documents used up their attempts, or were refused. The previous version of each stays searchable.

1. List them: `GET /api/v1/admin/failures`, or `SELECT error_code, count(*) FROM document_versions WHERE state = 'FAILED' GROUP BY 1`.
2. Act on the code:

| Code | Meaning | Do |
|---|---|---|
| `embedding_unavailable` | the embedding service was down | fix it, then retry |
| `embedding_rejected` | the service refused the text | check the model's limits; retrying does not help |
| `malware_detected` | the scanner refused the file | tell the owner; do not retry |
| `content_missing` | the stored file is gone | restore it from backup or upload it again |
| `internal` | anything else | search the logs for the document ID |
| other codes | the parser refused the file: encrypted, empty, too large, wrong type | tell the owner |

3. Retry one: `POST /api/v1/admin/failures/{id}/retry`.

## Slow ingestion

**Means:** new versions take more than 5 minutes at p95.

1. Compare `rag_ingest_stage_seconds` by `stage`. Parsing scales with `worker-ingest`; embedding and publishing with `worker-embed`.
2. A bulk load or a new index generation uses the low-priority queue and should not delay normal updates.
3. Add workers: `dc up -d --scale worker-embed=2`. Watch question latency, because publishing and questions share PostgreSQL.

## Index drift

**Means:** reconciliation found a difference and repaired it. One small event after a crash is normal. Repeated events are a bug or manual changes.

| Kind | Meaning | Repair |
|---|---|---|
| `stale_entries` | index rows of a deleted or old version | deleted at once |
| `missing_entries` | a live document is not fully indexed | queued again; if it keeps returning, search the logs for "cannot be indexed again" |
| `wrong_permissions` | index rows disagree with the document | copied again. No leak: text is loaded only after a check against the document |
| `leftover_blobs` | files without a version | deleted after two runs |
| `lost_blobs` | the original file is gone | **needs a person:** restore from backup or upload again. Search still works |

"too many unknown files; none were removed" usually means that the workers use the wrong database or folder. Check `RAG_DATABASE__*` and `RAG_BLOB__ROOT` before anything else.

## Source sync stopped

**Means:** the watched folder could not be listed, or so many documents disappeared at once that deletions were stopped.

1. Is the folder mounted and complete? `dc logs --since 15m worker-maintenance`.
2. Restore the folder. The next run continues.
3. If the mass deletion is real, delete the documents through the API. There is no switch that skips this check.

## API errors

1. `rag_http_request_seconds_count{status=~"5.."}` by route shows where.
2. `readyz` returns 503: PostgreSQL. Check `dc ps postgres`, disk space and `SELECT count(*), state FROM pg_stat_activity GROUP BY 2`.
3. 503 with `Retry-After` means that a limit was reached: `RAG_LIMITS__MAX_IN_FLIGHT`.

## Redis down

**Means:** Redis is unreachable. Each process limits on its own, more strictly. Users may see 429 early. Bring Redis back; nothing else is needed.

## Degraded answers

**Means:** more than 5% of questions were answered without one component, or show sources without a written answer.

`rag_degraded_total` by `component`:

| Component | Meaning | Do |
|---|---|---|
| `llm` | the model failed, refused or was too slow | check the provider; the breaker tries again by itself |
| `cost_cap` | the token or cost limit of this process is used up | decide whether to raise `RAG_LLM__RUN_COST_CAP_PAISE`, then restart. It resets on restart |
| `external_policy` | passages are too confidential for an outside model | intended; the tenant setting `external_llm_max_class` changes it |
| `vector`, `keyword`, `rerank` | that step was skipped | check the embedding or reranking service |

## Someone could read something they should not

1. Remove access first: change the document's permissions, or remove the user from the group. Both apply to the next question.
2. Find who received it: `SELECT user_id, id, created_at FROM messages WHERE context_documents @> ARRAY['<document id>'::uuid]`.
3. Check who changed what: `SELECT * FROM audit_events WHERE target LIKE '%<document id>%'`.
4. Deleting the document also removes the text of stored answers that used it.

## Changing the embedding model or the chunking

1. `rag index --action=create [--strategy=...]` with the owner's credentials. The maintenance worker fills it, and live updates go to both.
2. `rag index --action=list`, then `rag eval --generation=N` to compare.
3. `rag index --action=activate --generation=N`. It refuses while documents are missing.
4. To go back, activate the old number. When you are sure, `rag index --action=retire --generation=OLD` deletes it.

## Backup and restore

PostgreSQL and the file store are the only data that matter. Back up PostgreSQL first and the files after it, so that every version in the backup has its file. After a restore, start the workers: the outbox, the sweep and reconciliation bring the indexes back in line. No restore has been rehearsed yet.
