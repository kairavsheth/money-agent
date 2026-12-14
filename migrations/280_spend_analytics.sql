-- 280_spend_analytics.sql: spends and obligations, and the cards that watch spends (backend/spending).
--
-- Kairav (2026-12-14): money splits into voluntary spends (could be avoided: the target of analytics)
-- and obligations (insurance, investments and SIPs, EMIs, rent, bills, staff pay, fees: can't be
-- avoided). Each category has a default class in code; spend_class keeps the household's own choice
-- for a category account or a whole group ("Expenses:Food"), the longest match winning.
--
-- spend_quiet: "It's expected" on a spending-up card keeps that category's cards away for a while,
-- for that member only.

BEGIN;

CREATE TABLE spend_class (
  household_id      BIGINT NOT NULL REFERENCES household(id),
  category          TEXT NOT NULL CHECK (category LIKE 'Expenses:%'),
  class             TEXT NOT NULL CHECK (class IN ('spend', 'obligation')),
  set_by_member_id  BIGINT REFERENCES member(id),
  updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (household_id, category)
);
ALTER TABLE spend_class ENABLE ROW LEVEL SECURITY;
CREATE POLICY spend_class_household ON spend_class FOR SELECT USING (household_id = app_household());
GRANT SELECT ON spend_class TO money_app;

CREATE TABLE spend_quiet (
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  grp           TEXT NOT NULL,            -- "Expenses:Food", or '' for all spends together
  until         DATE NOT NULL,
  PRIMARY KEY (member_id, grp)
);
ALTER TABLE spend_quiet ENABLE ROW LEVEL SECURITY;
CREATE POLICY spend_quiet_own ON spend_quiet FOR SELECT USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT ON spend_quiet TO money_app;

-- Inbox kinds: new cards (added to whatever kinds exist, so parallel migrations compose).
DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  IF def IS NULL THEN
    RETURN;
  END IF;
  SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '([a-z_0-9]+)', 'g') AS m
    WHERE m[1] NOT IN ('kind', 'any', 'array', 'text', 'check', 'in');
  kinds := kinds || ARRAY['spend_jump','spend_kudos'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ',') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
