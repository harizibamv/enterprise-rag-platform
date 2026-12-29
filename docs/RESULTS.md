# Results

Only measurements. Targets and estimates are in `DESIGN.md`.

**Computer:** Windows 11 laptop, 16 logical CPUs, about 16 GB RAM, one Samsung NVMe SSD, Docker Desktop with 7.5 GB for all containers. Containers of other projects were running at the same time, so these numbers are noisy. Embedding, reranking and the model are deterministic fakes, which cost almost no time.

## Failure tests

`task test:failure`, 2026-12-29: every test passed. Selected output:

| Test | Result |
|---|---|
| Worker killed at the start and end of each of 5 stages | all 10 cases recovered; the index held each source passage exactly once |
| Access removed while questions ran | 25 answers before the removal, 47 questions after it, 0 leaks |
| Reads during 11 updates of one document | 268 reads, each saw exactly one version |
| Embedder, reranker and model failing alone and together | the documented fallback each time |

**Bulk re-index during live questions** (301 documents, 2,101 entries, one question at a time):

| | Questions | p50 | p95 |
|---|---|---|---|
| Before | 150 | 37.4 ms | 101.5 ms |
| During | 219 | 48.0 ms | 80.3 ms |

The p95 was not higher during the re-index. With so few questions and other work on the computer, the difference between the two p95 values is noise.

## Ingestion

`task load:fill -- --documents=4800`, 2026-12-29. Each document has 40 chunks. The database was on the same SSD.

| | |
|---|---|
| Uploaded | 4,800 documents in 14.9 s |
| All searchable | after 350.9 s |
| Throughput | **821 documents per minute**, about 547 chunks per second |
| Index afterwards | 200,458 entries at 384 dimensions |
| Database size | 1,049 MB, of which HNSW 224 MB and GIN 73 MB |

## Ten minutes at 50 questions per second

`task load:ask -- --rate=50 --duration=10m`, 2026-12-29, 200,458 index entries. 200 people in 60 teams, half with narrow access. The answer cache was never hit. The API used 40 database connections, a setting that was later taken back (see below).

30,000 questions in 600 s. 12,237 answered, 6,706 asked for clarification, 11,057 not found, 0 errors, 0 with a component missing.

| Measured by the client | p50 | p95 | p99 | max |
|---|---|---|---|---|
| First text | 50 ms | 125 ms | 217 ms | 937 ms |
| Whole answer | 67 ms | 151 ms | 261 ms | 1,000 ms |

| Stage, from the server's histogram | mean | p50 | p95 | p99 |
|---|---|---|---|---|
| Authorise | 1.4 ms | 1 | 2 | 9 |
| Vector search | 15.5 ms | 13 | 45 | 85 |
| Keyword search | 24.8 ms | 15 | 90 | 174 |
| Both searches in parallel | 34.3 ms | 24 | 95 | 182 |
| Load text | 3.5 ms | 3 | 8 | 22 |
| Generate (fake model) | 36.6 ms | 36 | 49 | 79 |

The histogram values are estimates between bucket limits.

## Same load, before and after a change

50 questions per second for 60 s, 301,258 index entries, 2026-12-29. The versions ran in the order A, B, C, C, B, A, each after a 20 s warm-up or directly after a run of the same version.

- **A:** keyword search ranks every matching chunk; 20 connections.
- **B:** words are left out when they match more than 10,000 chunks together; 20 connections. **This is what the project uses.**
- **C:** as B, with 40 connections.

| Version | Failed | First text p50 | First text p95 | First text p99 |
|---|---|---|---|---|
| A, run 1 | 1,959 of 3,000 | 2,317 ms | 2,635 ms | 3,008 ms |
| A, run 2 | 678 of 3,000 | 2,205 ms | 2,322 ms | 2,797 ms |
| B, run 1 | 0 | 78 ms | 199 ms | 310 ms |
| B, run 2 | 0 | 70 ms | 224 ms | 640 ms |
| C, run 1 | 0 | 84 ms | 846 ms | 1,343 ms |
| C, run 2 | 0 | 98 ms | 819 ms | 1,247 ms |

Latencies count only questions that returned text. The difference between A and B is far larger than the noise. The two C runs came one after the other, so something else on the computer could have slowed both. They only show no benefit from 40 connections, which is why 20 was kept.

## Ingestion while questions run

50 questions per second for 60 s at each step, 40 connections, index growing from 200,458 to about 300,000 entries.

| Documents per minute, wanted | Reached | First text p50 | First text p95 |
|---|---|---|---|
| 0 | 0 | 66 ms | 1,352 ms |
| 120 | 117 | 66 ms | 846 ms |
| 300 | 294 | 64 ms | 176 ms |
| 600 | 416 | 332 ms | 1,550 ms |
| no limit | not recorded | 2,620 ms | 3,356 ms |

The p95 without ingestion was worse than with it, so the p95 values at the first three steps are noise. The median is steady up to 300 documents per minute and five times higher at 600.

## Search quality with a large index

`task eval`, 150 demo questions, 125 of them with an answer, 200,458 index entries, fake embedder and reranker. These figures catch regressions. They say nothing about real semantic search.

| Method | Recall@10 | MRR@10 | p50 | p95 | Leaks |
|---|---|---|---|---|---|
| Keyword | 0.880 | 0.797 | 6.7 ms | 15.3 ms | 0 |
| Vector | 0.808 | 0.693 | 17.2 ms | 35.7 ms | 0 |
| Hybrid | 0.880 | 0.786 | 15.3 ms | 20.8 ms | 0 |
| Hybrid, reranked | 0.896 | 0.795 | 17.0 ms | 22.9 ms | 0 |

## Discarded runs

- A run at 50 questions per second in which 801 of 3,000 failed. Test suites of two other projects had started, the CPU was at 97% and 1.1 GB of memory was free. It does show that the service has little to spare at this rate on this computer.
- An earlier comparison of keyword search (671 ms and 37 ms), because the question mix changed at the same time.

## Not measured yet

- The rate at which the service stops keeping up on a quiet computer.
- Retrieval with the real embedding and reranking models.
- Anything with the real Claude API.
