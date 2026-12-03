-- 032_tax_plan.sql: P5 planning. Unit prices for holdings (harvesting needs a market value), the
-- advance-tax instalment schedule as a rule, and inbox kinds for the two reminders.
--
-- Prices are market data, not tax figures: a fund's NAV from a CAS statement or AMFI's daily file,
-- or a price the owner types. Instruments are shared across households, and so are their prices.

BEGIN;

CREATE TABLE instrument_price (
  instrument_id  BIGINT NOT NULL REFERENCES instrument(id),
  as_of          DATE NOT NULL,
  source         TEXT NOT NULL CHECK (source IN ('cas','amfi','manual')),
  price_paise    NUMERIC(24,4) NOT NULL CHECK (price_paise > 0),   -- per unit; a rate, so not whole paise
  recorded_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (instrument_id, as_of, source)
);
GRANT SELECT ON instrument_price TO money_app;

-- The instalments of advance tax: each due date (month-day inside the financial year) and the
-- share of the year's tax that must be paid by then, cumulatively. Read per tax year.
INSERT INTO rule_def (rule_key, tier, lookup, description, value_schema) VALUES
 ('advance_tax.instalments', 1, 'tax_year',
  'Advance-tax instalments for the tax year: due date (MM-DD within the financial year) and the cumulative percentage of the year''s tax due by then',
  '{"type":"object","required":["instalments"],"additionalProperties":false,"properties":{"instalments":{"type":"array","minItems":1,"items":{"type":"object","required":["due","cumulative_pct"],"additionalProperties":false,"properties":{"due":{"type":"string","pattern":"^[0-1][0-9]-[0-3][0-9]$"},"cumulative_pct":{"type":"integer","minimum":0,"maximum":100}}}}}}');

-- A DRAFT seed like schema.sql's: no source quote, so it cannot be activated until the owner attaches
-- the text of section 211 and cites it.
INSERT INTO rule_version (rule_key, value, effective, extracted_by, source_id) VALUES
 ('advance_tax.instalments',
  '{"instalments":[{"due":"06-15","cumulative_pct":15},{"due":"09-15","cumulative_pct":45},{"due":"12-15","cumulative_pct":75},{"due":"03-15","cumulative_pct":100}]}',
  daterange('2016-04-01', NULL, '[)'), 'seed', 1);

-- Inbox kinds: a harvesting reminder before the year ends, and an advance-tax reminder before each
-- instalment. Appended to whatever the constraint allows by now; written back as a quoted IN list.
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
  kinds := kinds || ARRAY['tax_harvest','advance_tax'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ', ') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
