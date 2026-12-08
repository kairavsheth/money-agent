-- 160_splitwise_expect.sql: a split the member marks on a payment expects a Splitwise expense
-- (Kairav, 2026-12-08: "if I'm creating a split, it should expect a matching split on Splitwise,
-- and if there is none, prompt me to add it or match it with an existing one").
--
--  * splitwise_expect: one row per filed payment the member said was split. It waits for the
--    Splitwise expense that matches the payment; after a few days without one, a card offers
--    "Add to Splitwise" (a draft with the people and shares, created only when the member taps
--    Add), "Match to existing" (nearby Splitwise expenses) or "Not splitting".
--      waiting   no Splitwise expense matched yet
--      creating  the member tapped Add; the call to Splitwise is running (or failed half way)
--      created   added to Splitwise from here (created_expense_id); the next sync matches it
--      matched   a Splitwise expense is matched to the payment (link_id)
--      not_split the member said it isn't split after all
--      dropped   the split was taken off the payment
--    differs: on a match, how Splitwise's people or shares differ from what the member said.
--  * splitwise_link.people: who was on the expense, with paid and owed shares, so a match can be
--    checked against the split the member gave.
--  * splitwise_contact.people_ids: a group's other members' Splitwise ids, beside their names, so
--    a draft for a group split names the right people.

BEGIN;

CREATE TABLE IF NOT EXISTS splitwise_expect (
  id                  BIGSERIAL PRIMARY KEY,
  household_id        BIGINT NOT NULL REFERENCES household(id),
  member_id           BIGINT NOT NULL REFERENCES member(id),
  proposal_id         BIGINT NOT NULL UNIQUE REFERENCES txn_proposal(id),
  entry_id            BIGINT NOT NULL REFERENCES journal_entry(id),
  amount_paise        BIGINT NOT NULL CHECK (amount_paise > 0),
  paid_on             DATE NOT NULL,
  people              TEXT[] NOT NULL DEFAULT '{}',
  group_id            BIGINT,
  group_name          TEXT,
  shares              JSONB,
  status              TEXT NOT NULL DEFAULT 'waiting'
                      CHECK (status IN ('waiting','creating','created','matched','not_split','dropped')),
  link_id             BIGINT REFERENCES splitwise_link(id),
  created_expense_id  BIGINT,
  differs             TEXT,
  error               TEXT,
  created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS splitwise_expect_entry_idx ON splitwise_expect (entry_id);
CREATE INDEX IF NOT EXISTS splitwise_expect_open_idx ON splitwise_expect (household_id) WHERE status IN ('waiting','creating','created');
ALTER TABLE splitwise_expect ENABLE ROW LEVEL SECURITY;
CREATE POLICY splitwise_expect_own ON splitwise_expect FOR SELECT
  USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT ON splitwise_expect TO money_app;

ALTER TABLE splitwise_link ADD COLUMN IF NOT EXISTS people JSONB
  CHECK (people IS NULL OR jsonb_typeof(people) = 'array');

ALTER TABLE splitwise_contact ADD COLUMN IF NOT EXISTS people_ids BIGINT[] NOT NULL DEFAULT '{}';

-- Inbox kinds: a split with no Splitwise expense yet, and a match whose people or shares differ.
DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '([a-z_]+)', 'g') AS m
    WHERE m[1] NOT IN ('kind', 'any', 'array', 'text', 'check', 'in');
  kinds := kinds || ARRAY['splitwise_expected', 'splitwise_split_differs'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ',') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
