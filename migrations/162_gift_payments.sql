-- 162_gift_payments.sql: a gift says how it was paid (Kairav, 2026-12-14).
--
-- Before, a gift added in People was only a note: cash gifts never reached History or the cash
-- wallet. Now cash is booked from or into the member's wallet against Expenses:Gifts / Income:Gifts
-- (person_money.how = 'cash', entry_id set); UPI or bank is linked to the payment the member picks
-- (the payment is filed as a gift, so nothing counts twice), or noted with how = 'bank' until the
-- payment shows up and is filed as a gift, which then takes the note over (people.adoptNote); a thing
-- is a note (how = 'other'). No column changes: person_money already has how and entry_id.
--
-- gift_confirm: a cash gift the agent heard about, booked only on the member's tap (the money lane).

BEGIN;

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
  kinds := kinds || ARRAY['gift_confirm'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ',') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
