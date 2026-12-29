-- PostgreSQL's own statistics about words that occur in many chunks. Keyword search leaves the most
-- common ones out, because ranking every chunk that contains them is slow and tells little.
-- The application role cannot read statistics of a table with row-level security.
CREATE FUNCTION common_lexemes(p_generation bigint) RETURNS TABLE (lexeme text, chunks real)
LANGUAGE sql STABLE SECURITY DEFINER SET search_path = public, pg_temp AS $$
  SELECT w.lexeme, (w.share * c.reltuples)::real
    FROM pg_stats s
    JOIN pg_class c ON c.oid = to_regclass('search_entries_g' || p_generation)
    CROSS JOIN LATERAL unnest(s.most_common_elems::text::text[], s.most_common_elem_freqs) w(lexeme, share)
   WHERE s.schemaname = 'public' AND s.tablename = 'search_entries_g' || p_generation AND s.attname = 'tsv'
     AND w.lexeme IS NOT NULL AND c.reltuples > 0
$$;
REVOKE ALL ON FUNCTION common_lexemes(bigint) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION common_lexemes(bigint) TO rag_app;

---- create above / drop below ----

DROP FUNCTION common_lexemes(bigint);
