-- 005_people.sql: P3 people and pay.
--  * a pending proposal carries the three facts until it is posted (then txn_attribution holds them)
--  * money moved between household accounts is paired and moved to a transfer clearing account, so it
--    is neither spending nor income, and it settles what members owe each other
--  * Splitwise expenses and settle-ups are matched to the bank entries that paid them

BEGIN;

ALTER TABLE txn_proposal
  ADD COLUMN spent_by_member_id  BIGINT REFERENCES member(id),
  ADD COLUMN spent_for           TEXT CHECK (spent_for IN ('member','family','shared')),
  ADD COLUMN spent_for_member_id BIGINT REFERENCES member(id),
  ADD COLUMN attribution         JSONB NOT NULL DEFAULT '{}';   -- which signal filled each fact

-- One row per pair of entries that moved money between two household accounts.
CREATE TABLE household_transfer (
  id               BIGSERIAL PRIMARY KEY,
  household_id     BIGINT NOT NULL REFERENCES household(id),
  out_entry_id     BIGINT NOT NULL UNIQUE REFERENCES journal_entry(id),   -- money left from_registry
  in_entry_id      BIGINT NOT NULL UNIQUE REFERENCES journal_entry(id),   -- money reached to_registry
  from_registry_id BIGINT NOT NULL REFERENCES account_registry(id),
  to_registry_id   BIGINT NOT NULL REFERENCES account_registry(id),
  amount_paise     BIGINT NOT NULL CHECK (amount_paise > 0),
  out_reclass_entry_id BIGINT REFERENCES journal_entry(id),
  in_reclass_entry_id  BIGINT REFERENCES journal_entry(id),
  method           TEXT NOT NULL CHECK (method IN ('auto','manual')),
  created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (from_registry_id <> to_registry_id)
);

-- A Splitwise expense (or settle-up) and the bank entry that paid (or received) it.
CREATE TABLE splitwise_match (
  link_id           BIGINT PRIMARY KEY REFERENCES splitwise_link(id),
  household_id      BIGINT NOT NULL REFERENCES household(id),
  bank_entry_id     BIGINT NOT NULL REFERENCES journal_entry(id),
  reclass_entry_id  BIGINT REFERENCES journal_entry(id),
  score             NUMERIC(4,3) NOT NULL,
  method            TEXT NOT NULL CHECK (method IN ('auto','confirmed')),
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX splitwise_match_bank_idx ON splitwise_match (bank_entry_id);

-- A model's reading of a message, once the member confirmed it, scores the models (router.Record).
ALTER TABLE parse_attempt ADD COLUMN labelled_at TIMESTAMPTZ;

CREATE INDEX txn_attribution_open_idx ON txn_attribution (household_id) WHERE spent_by_member_id IS NULL OR spent_for IS NULL;

-- Row-level security: these are visible when the entries are.
ALTER TABLE household_transfer ENABLE ROW LEVEL SECURITY;
CREATE POLICY household_transfer_read ON household_transfer FOR SELECT
  USING (household_id = app_household() AND (can_see_entry(out_entry_id) OR can_see_entry(in_entry_id)));
GRANT SELECT ON household_transfer TO money_app;

ALTER TABLE splitwise_match ENABLE ROW LEVEL SECURITY;
CREATE POLICY splitwise_match_read ON splitwise_match FOR SELECT
  USING (household_id = app_household() AND can_see_entry(bank_entry_id));
GRANT SELECT ON splitwise_match TO money_app;

-- Inbox kinds: a details question unanswered for 3 days goes to the account's manager; suggested
-- settle-ups; Splitwise items no bank entry explains. Appended to whatever the constraint allows.
DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  -- The constraint may read kind IN (...), ARRAY['a'::text, ...] or '{a,b}'::text[]: take every word
  -- that isn't SQL.
  SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '([a-z_]+)', 'g') AS m
    WHERE m[1] NOT IN ('kind', 'any', 'array', 'text', 'check', 'in');
  kinds := kinds || ARRAY['details_overdue','settle_up','splitwise_unmatched'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  -- Written back as a quoted IN list, the form every other migration can read.
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ',') FROM unnest(kinds) AS k) || '))';
END $$;

-- What the matcher needs from each Splitwise item, kept by Sync. paid_share_paise is NULL for links
-- synced before P3: they aren't matched until Splitwise sends a newer version.
ALTER TABLE splitwise_link
  ADD COLUMN paid_share_paise BIGINT,
  ADD COLUMN is_payment       BOOLEAN NOT NULL DEFAULT false,
  ADD COLUMN description      TEXT NOT NULL DEFAULT '',
  ADD COLUMN expense_date     DATE;

-- The category the reclass took the money from, so a later change of category can redo it.
ALTER TABLE splitwise_match
  ADD COLUMN from_account_id BIGINT REFERENCES account(id);

COMMIT;
