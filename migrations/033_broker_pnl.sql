-- 033_broker_pnl.sql: P5 exit check: a broker's realised P&L report compared with the sales worked out here. A
-- difference that no known difference in method explains becomes an inbox item.

BEGIN;

-- Copied from 032: reads both forms the kind constraint is stored in ('{a,b}'::text[] after 020,
-- and the quoted list), so the existing kinds are kept.
DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  IF def LIKE '%{%' THEN
    kinds := string_to_array(substring(def from '\{([a-z_,]*)\}'), ',');
  ELSE
    SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '''([a-z_]+)''', 'g') AS m;
  END IF;
  kinds := kinds || ARRAY['broker_pnl_mismatch'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ', ') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
