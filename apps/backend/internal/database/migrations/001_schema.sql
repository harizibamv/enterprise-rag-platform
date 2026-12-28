CREATE EXTENSION IF NOT EXISTS vector;

-- Roles belong to the whole cluster, so creation must tolerate other databases and concurrent runs.
DO $$ BEGIN CREATE ROLE rag_app NOLOGIN; EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL; END $$;
-- Owns the keyword search function. It can read search_entries and nothing else.
DO $$ BEGIN CREATE ROLE rag_search NOLOGIN; EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL; END $$;

CREATE FUNCTION current_tenant() RETURNS uuid LANGUAGE sql STABLE AS
$$ SELECT nullif(current_setting('app.tenant_id', true), '')::uuid $$;

CREATE TABLE tenants (
  id uuid PRIMARY KEY,
  external_id text NOT NULL UNIQUE,
  name text NOT NULL,
  acronyms jsonb NOT NULL DEFAULT '{}',
  external_llm_max_class smallint CHECK (external_llm_max_class BETWEEN 0 AND 3),
  created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE users (
  tenant_id uuid NOT NULL REFERENCES tenants(id),
  id uuid NOT NULL,
  subject text NOT NULL,
  role text NOT NULL DEFAULT 'member' CHECK (role IN ('member', 'admin')),
  clearance smallint NOT NULL DEFAULT 1 CHECK (clearance BETWEEN 0 AND 3),
  active boolean NOT NULL DEFAULT true,
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, id),
  UNIQUE (tenant_id, subject)
);

CREATE TABLE groups (
  tenant_id uuid NOT NULL REFERENCES tenants(id),
  id text NOT NULL CHECK (id ~ '^[a-z0-9][a-z0-9_-]{0,62}$'),
  PRIMARY KEY (tenant_id, id)
);

CREATE TABLE group_members (
  tenant_id uuid NOT NULL,
  group_id text NOT NULL,
  user_id uuid NOT NULL,
  PRIMARY KEY (tenant_id, group_id, user_id),
  FOREIGN KEY (tenant_id, group_id) REFERENCES groups(tenant_id, id) ON DELETE CASCADE,
  FOREIGN KEY (tenant_id, user_id) REFERENCES users(tenant_id, id) ON DELETE CASCADE
);
CREATE INDEX group_members_user ON group_members (tenant_id, user_id);

-- One row per distinct list of principals, shared by every document that has the same list.
CREATE TABLE acl_sets (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  tenant_id uuid NOT NULL REFERENCES tenants(id),
  principals text[] NOT NULL CHECK (cardinality(principals) BETWEEN 1 AND 500),
  hash bytea NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tenant_id, hash)
);
CREATE INDEX acl_sets_principals ON acl_sets USING gin (principals);

CREATE TABLE sources (
  tenant_id uuid NOT NULL REFERENCES tenants(id),
  id uuid NOT NULL,
  kind text NOT NULL CHECK (kind IN ('upload', 'folder')),
  name text NOT NULL,
  config jsonb NOT NULL DEFAULT '{}',
  item_count int NOT NULL DEFAULT 0,
  last_sync_at timestamptz,
  last_success_at timestamptz,
  last_error text,
  PRIMARY KEY (tenant_id, id),
  UNIQUE (tenant_id, name)
);

CREATE TABLE documents (
  tenant_id uuid NOT NULL REFERENCES tenants(id),
  id uuid NOT NULL,
  source_id uuid NOT NULL,
  source_item_id text NOT NULL,
  title text NOT NULL,
  acl_set_id bigint NOT NULL REFERENCES acl_sets(id),
  classification smallint NOT NULL CHECK (classification BETWEEN 0 AND 3),
  acl_changed_at timestamptz,
  latest_version int NOT NULL DEFAULT 0,
  active_version int,
  created_by uuid,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  deleted_at timestamptz,
  PRIMARY KEY (tenant_id, id),
  UNIQUE (tenant_id, source_id, source_item_id),
  FOREIGN KEY (tenant_id, source_id) REFERENCES sources(tenant_id, id)
);
CREATE INDEX documents_acl ON documents (tenant_id, acl_set_id) WHERE deleted_at IS NULL;
CREATE INDEX documents_acl_pending ON documents (tenant_id, acl_changed_at) WHERE acl_changed_at IS NOT NULL;

CREATE TABLE document_versions (
  tenant_id uuid NOT NULL,
  document_id uuid NOT NULL,
  version int NOT NULL,
  content_hash bytea NOT NULL,
  blob_key text NOT NULL,
  filename text NOT NULL,
  size_bytes bigint NOT NULL,
  mime text NOT NULL DEFAULT '',
  state text NOT NULL CHECK (state IN ('DISCOVERED','INGESTING','PROCESSING','CHUNKING','EMBEDDING','INDEXED','FAILED','RETRYING','DELETED','SUPERSEDED')),
  resume_state text,
  attempts int NOT NULL DEFAULT 0,
  error_code text,
  error text,
  trace_parent text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  indexed_at timestamptz,
  PRIMARY KEY (tenant_id, document_id, version),
  FOREIGN KEY (tenant_id, document_id) REFERENCES documents(tenant_id, id)
);
CREATE INDEX document_versions_unfinished ON document_versions (tenant_id, updated_at)
  WHERE state IN ('DISCOVERED','INGESTING','PROCESSING','CHUNKING','EMBEDDING','RETRYING');
CREATE INDEX document_versions_failed ON document_versions (tenant_id, document_id) WHERE state = 'FAILED';
CREATE INDEX document_versions_old ON document_versions (tenant_id, updated_at) WHERE state IN ('SUPERSEDED','DELETED');

CREATE TABLE chunks (
  tenant_id uuid NOT NULL,
  id text NOT NULL,
  document_id uuid NOT NULL,
  version int NOT NULL,
  strategy text NOT NULL,
  idx int NOT NULL,
  text text NOT NULL,
  heading text NOT NULL DEFAULT '',
  page_from int NOT NULL DEFAULT 0,
  page_to int NOT NULL DEFAULT 0,
  start_offset int NOT NULL,
  end_offset int NOT NULL,
  tokens int NOT NULL,
  suspicion smallint NOT NULL DEFAULT 0,
  PRIMARY KEY (tenant_id, id),
  FOREIGN KEY (tenant_id, document_id, version) REFERENCES document_versions(tenant_id, document_id, version) ON DELETE CASCADE
);
CREATE INDEX chunks_version ON chunks (tenant_id, document_id, version, strategy, idx);

-- An index generation fixes the embedding model, its dimensions and the chunking strategy.
CREATE TABLE index_generations (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  model text NOT NULL,
  model_version text NOT NULL,
  dims int NOT NULL CHECK (dims BETWEEN 1 AND 4000),
  strategy text NOT NULL,
  status text NOT NULL CHECK (status IN ('building', 'active', 'retired')),
  created_at timestamptz NOT NULL DEFAULT now(),
  activated_at timestamptz,
  retired_at timestamptz
);
CREATE UNIQUE INDEX index_generations_one_active ON index_generations ((true)) WHERE status = 'active';

CREATE TABLE chunk_embeddings (
  tenant_id uuid NOT NULL,
  generation_id bigint NOT NULL REFERENCES index_generations(id),
  chunk_id text NOT NULL,
  document_id uuid NOT NULL,
  version int NOT NULL,
  embedding halfvec NOT NULL,
  PRIMARY KEY (tenant_id, generation_id, chunk_id),
  FOREIGN KEY (tenant_id, chunk_id) REFERENCES chunks(tenant_id, id) ON DELETE CASCADE
);
CREATE INDEX chunk_embeddings_document ON chunk_embeddings (tenant_id, document_id, version);

-- Only what is searchable now. Publishing replaces a document's rows in one transaction.
CREATE TABLE search_entries (
  generation_id bigint NOT NULL,
  tenant_id uuid NOT NULL,
  chunk_id text NOT NULL,
  document_id uuid NOT NULL,
  version int NOT NULL,
  acl_set_id bigint NOT NULL,
  classification smallint NOT NULL,
  suspicion smallint NOT NULL DEFAULT 0,
  embedding halfvec NOT NULL,
  tsv tsvector NOT NULL,
  PRIMARY KEY (generation_id, tenant_id, chunk_id)
) PARTITION BY LIST (generation_id);

CREATE TABLE conversations (
  tenant_id uuid NOT NULL,
  id uuid NOT NULL,
  user_id uuid NOT NULL,
  title text NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, id),
  FOREIGN KEY (tenant_id, user_id) REFERENCES users(tenant_id, id)
);
CREATE INDEX conversations_user ON conversations (tenant_id, user_id, id DESC);
CREATE INDEX conversations_retention ON conversations (tenant_id, updated_at);

CREATE TABLE messages (
  tenant_id uuid NOT NULL,
  id uuid NOT NULL,
  conversation_id uuid NOT NULL,
  user_id uuid NOT NULL,
  question text NOT NULL,
  standalone text NOT NULL,
  answer text NOT NULL,
  status text NOT NULL,
  degraded text[] NOT NULL DEFAULT '{}',
  -- Every document whose text was in the prompt. Checked again before the answer is reused or shown.
  context_documents uuid[] NOT NULL DEFAULT '{}',
  citations jsonb NOT NULL DEFAULT '[]',
  trace_id text NOT NULL DEFAULT '',
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, id),
  FOREIGN KEY (tenant_id, conversation_id) REFERENCES conversations(tenant_id, id) ON DELETE CASCADE
);
CREATE INDEX messages_conversation ON messages (tenant_id, conversation_id, id);
CREATE INDEX messages_context ON messages USING gin (context_documents);

CREATE TABLE feedback (
  tenant_id uuid NOT NULL,
  message_id uuid NOT NULL,
  user_id uuid NOT NULL,
  rating smallint NOT NULL CHECK (rating IN (-1, 1)),
  comment text NOT NULL DEFAULT '',
  triage text NOT NULL DEFAULT 'new',
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, message_id, user_id),
  FOREIGN KEY (tenant_id, message_id) REFERENCES messages(tenant_id, id) ON DELETE CASCADE
);

CREATE TABLE retrieval_traces (
  tenant_id uuid NOT NULL,
  id uuid NOT NULL,
  trace_id text NOT NULL,
  user_id uuid NOT NULL,
  detail jsonb NOT NULL,
  created_at timestamptz NOT NULL,
  PRIMARY KEY (tenant_id, id, created_at)
) PARTITION BY RANGE (created_at);
CREATE INDEX retrieval_traces_trace ON retrieval_traces (tenant_id, trace_id);

CREATE TABLE llm_usage (
  tenant_id uuid NOT NULL,
  id uuid NOT NULL,
  user_id uuid NOT NULL,
  model text NOT NULL,
  input_tokens int NOT NULL,
  output_tokens int NOT NULL,
  cost_paise bigint NOT NULL,
  created_at timestamptz NOT NULL,
  PRIMARY KEY (tenant_id, id, created_at)
) PARTITION BY RANGE (created_at);

CREATE TABLE audit_events (
  tenant_id uuid NOT NULL,
  id uuid NOT NULL,
  actor text NOT NULL,
  action text NOT NULL,
  target text NOT NULL,
  detail jsonb NOT NULL DEFAULT '{}',
  created_at timestamptz NOT NULL,
  PRIMARY KEY (tenant_id, id, created_at)
) PARTITION BY RANGE (created_at);

CREATE TABLE outbox (
  id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  -- The queue rejects repeated task IDs. A counter would restart in a restored database and lose work.
  key uuid NOT NULL DEFAULT gen_random_uuid(),
  tenant_id uuid NOT NULL,
  queue text NOT NULL,
  topic text NOT NULL,
  payload jsonb NOT NULL,
  -- Retries with backoff are written with a later time. The queue then delays delivery.
  run_at timestamptz NOT NULL DEFAULT now(),
  created_at timestamptz NOT NULL DEFAULT now(),
  dispatched_at timestamptz
);
CREATE INDEX outbox_pending ON outbox (id) WHERE dispatched_at IS NULL;
CREATE INDEX outbox_done ON outbox (dispatched_at) WHERE dispatched_at IS NOT NULL;

CREATE TABLE idempotency_keys (
  tenant_id uuid NOT NULL,
  user_id uuid NOT NULL,
  key text NOT NULL CHECK (length(key) BETWEEN 1 AND 200),
  request_hash bytea NOT NULL,
  response jsonb NOT NULL,
  created_at timestamptz NOT NULL DEFAULT now(),
  PRIMARY KEY (tenant_id, user_id, key)
);

-- Second barrier: the application role sees only the tenant set in its transaction.
DO $$
DECLARE t text;
BEGIN
  FOREACH t IN ARRAY ARRAY['users','groups','group_members','acl_sets','sources','documents','document_versions','chunks',
    'chunk_embeddings','search_entries','conversations','messages','feedback','retrieval_traces','llm_usage','audit_events','idempotency_keys'] LOOP
    EXECUTE format('ALTER TABLE %I ENABLE ROW LEVEL SECURITY', t);
    EXECUTE format('CREATE POLICY tenant_isolation ON %I TO rag_app USING (tenant_id = (SELECT current_tenant())) WITH CHECK (tenant_id = (SELECT current_tenant()))', t);
    EXECUTE format('GRANT SELECT, INSERT, UPDATE, DELETE ON %I TO rag_app', t);
  END LOOP;
END $$;
GRANT SELECT ON tenants, index_generations TO rag_app;
GRANT SELECT, INSERT, UPDATE, DELETE ON outbox TO rag_app;
REVOKE UPDATE, DELETE ON audit_events FROM rag_app;

-- With row-level security a direct "tsv @@ query" cannot use the GIN index, because that operator is
-- not leakproof. This function runs as rag_search, whose policy is unconditional, and applies the
-- tenant itself. It takes no tenant argument, so a caller cannot ask for another one.
CREATE POLICY search_function ON search_entries FOR SELECT TO rag_search USING (true);
GRANT SELECT ON search_entries TO rag_search;

CREATE FUNCTION search_keyword(p_generation bigint, p_query tsquery, p_acl bigint[], p_clearance smallint, p_limit int)
RETURNS TABLE (chunk_id text, document_id uuid, version int, score real)
LANGUAGE plpgsql STABLE SECURITY DEFINER SET search_path = public, pg_temp AS $$
DECLARE v_tenant uuid := current_tenant();
BEGIN
  IF v_tenant IS NULL THEN RAISE EXCEPTION 'tenant is not set' USING ERRCODE = 'insufficient_privilege'; END IF;
  -- Dynamic SQL gives the planner the generation as a constant, so only one partition is opened.
  RETURN QUERY EXECUTE format(
    'SELECT e.chunk_id, e.document_id, e.version, (ts_rank_cd(e.tsv, $1, 1) / (1 + e.suspicion))::real AS score
       FROM search_entries e
      WHERE e.generation_id = %s AND e.tenant_id = $2 AND e.tsv @@ $1
        AND e.acl_set_id = ANY($3) AND e.classification <= $4
      ORDER BY score DESC, e.chunk_id LIMIT $5', p_generation)
  USING p_query, v_tenant, p_acl, p_clearance, p_limit;
END $$;
ALTER FUNCTION search_keyword(bigint, tsquery, bigint[], smallint, int) OWNER TO rag_search;
REVOKE ALL ON FUNCTION search_keyword(bigint, tsquery, bigint[], smallint, int) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION search_keyword(bigint, tsquery, bigint[], smallint, int) TO rag_app;

-- Creates the partition and indexes for a generation. Run by the owner only.
CREATE FUNCTION create_generation(p_model text, p_model_version text, p_dims int, p_strategy text) RETURNS bigint
LANGUAGE plpgsql AS $$
DECLARE g bigint; p text;
BEGIN
  INSERT INTO index_generations (model, model_version, dims, strategy, status)
  VALUES (p_model, p_model_version, p_dims, p_strategy, 'building') RETURNING id INTO g;
  p := 'search_entries_g' || g;
  EXECUTE format('CREATE TABLE %I PARTITION OF search_entries (CONSTRAINT dims_match CHECK (vector_dims(embedding) = %s)) FOR VALUES IN (%s)', p, p_dims, g);
  EXECUTE format('CREATE INDEX ON %I USING hnsw ((embedding::halfvec(%s)) halfvec_cosine_ops)', p, p_dims);
  EXECUTE format('CREATE INDEX ON %I USING gin (tsv) WITH (fastupdate = off)', p);
  EXECUTE format('CREATE INDEX ON %I (tenant_id, acl_set_id)', p);
  EXECUTE format('CREATE INDEX ON %I (document_id)', p);
  RETURN g;
END $$;
REVOKE ALL ON FUNCTION create_generation(text, text, int, text) FROM PUBLIC;

-- Keeps time partitions ahead of the clock and drops expired ones. Called by the maintenance worker.
CREATE FUNCTION maintain_partitions(p_now timestamptz) RETURNS int
LANGUAGE plpgsql SECURITY DEFINER SET search_path = public, pg_temp AS $$
DECLARE
  r record; d timestamptz; part text; step interval; changed int := 0; child record;
BEGIN
  PERFORM pg_advisory_xact_lock(7241001);
  FOR r IN SELECT * FROM (VALUES ('retrieval_traces', 'day', interval '30 days'),
                                 ('llm_usage', 'month', interval '13 months'),
                                 ('audit_events', 'month', interval '12 months')) v(tbl, unit, keep) LOOP
    step := ('1 ' || r.unit)::interval;
    FOR i IN 0..3 LOOP
      d := date_trunc(r.unit, p_now, 'UTC') + i * step;
      part := r.tbl || '_' || to_char(d AT TIME ZONE 'UTC', 'YYYYMMDD');
      IF to_regclass(part) IS NULL THEN
        EXECUTE format('CREATE TABLE %I PARTITION OF %I FOR VALUES FROM (%L) TO (%L)', part, r.tbl, d, d + step);
        changed := changed + 1;
      END IF;
    END LOOP;
    FOR child IN SELECT c.relname FROM pg_inherits h JOIN pg_class c ON c.oid = h.inhrelid
                  WHERE h.inhparent = r.tbl::regclass LOOP
      IF to_timestamp(right(child.relname, 8), 'YYYYMMDD') + step < p_now - r.keep THEN
        EXECUTE format('DROP TABLE %I', child.relname);
        changed := changed + 1;
      END IF;
    END LOOP;
  END LOOP;
  RETURN changed;
END $$;
REVOKE ALL ON FUNCTION maintain_partitions(timestamptz) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION maintain_partitions(timestamptz) TO rag_app;
SELECT maintain_partitions(now());

---- create above / drop below ----

DROP FUNCTION maintain_partitions(timestamptz);
DROP FUNCTION create_generation(text, text, int, text);
DROP FUNCTION search_keyword(bigint, tsquery, bigint[], smallint, int);
DROP TABLE idempotency_keys, outbox, audit_events, llm_usage, retrieval_traces, feedback, messages, conversations,
  search_entries, chunk_embeddings, index_generations, chunks, document_versions, documents, sources, acl_sets,
  group_members, groups, users, tenants;
DROP FUNCTION current_tenant();
