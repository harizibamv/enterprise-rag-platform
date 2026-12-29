-- Stored answers can quote a document. When it is deleted, those answers lose their text.
-- This is a function for the same reason as search_keyword: the array operator is not leakproof, so
-- under row-level security the GIN index on context_documents would not be used.
CREATE FUNCTION scrub_messages(p_document uuid) RETURNS bigint
LANGUAGE plpgsql SECURITY DEFINER SET search_path = public, pg_temp AS $$
DECLARE v_tenant uuid := current_tenant(); n bigint;
BEGIN
  IF v_tenant IS NULL THEN RAISE EXCEPTION 'tenant is not set' USING ERRCODE = 'insufficient_privilege'; END IF;
  UPDATE messages SET answer = '', citations = '[]'
   WHERE tenant_id = v_tenant AND context_documents @> ARRAY[p_document] AND (answer <> '' OR citations <> '[]');
  GET DIAGNOSTICS n = ROW_COUNT;
  RETURN n;
END $$;
REVOKE ALL ON FUNCTION scrub_messages(uuid) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION scrub_messages(uuid) TO rag_app;

---- create above / drop below ----

DROP FUNCTION scrub_messages(uuid);
