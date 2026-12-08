-- 161_people_ledger.sql: N1 people ledger, loans and gifts (backend/people).
--  * loan_account: the ledger accounts that hold money lent to (Assets:Loans:<member>:<person>) or
--    borrowed from (Liabilities:Loans:<member>:<person>) one person, so a filed payment says who.
--  * person_money: one row per loan, repayment, forgiven loan or gift. Loans always have a ledger
--    entry (a filed payment, cash from the member's wallet, or an earlier loan against opening
--    balances); a gift may have none (an envelope at a wedding, a present that was a thing).
--  * loan_nudge: when the next gentle reminder about one person's open loan is due.
--  * inbox kinds: loan_reminder (to the lender), loan_owed (to the borrower), loan_found (a payment
--    and a matching one back that look like a loan), loan_confirm (a loan the agent heard about,
--    to record on the member's tap).
--  * dictation intents loan and gift.

BEGIN;

CREATE TABLE loan_account (
  account_id    BIGINT PRIMARY KEY REFERENCES account(id),
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  person        TEXT NOT NULL CHECK (length(btrim(person)) BETWEEN 1 AND 80),
  person_key    TEXT NOT NULL,
  direction     TEXT NOT NULL CHECK (direction IN ('lent','borrowed')),
  contact_id    BIGINT REFERENCES contact(id),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (member_id, person_key, direction)
);

CREATE TABLE person_money (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),            -- whose loan or gift
  person        TEXT CHECK (person IS NULL OR length(btrim(person)) BETWEEN 1 AND 80),
  person_key    TEXT,                                            -- contacts.NameKey of person
  contact_id    BIGINT REFERENCES contact(id),
  kind          TEXT NOT NULL CHECK (kind IN ('lent','borrowed','repaid_to_me','repaid_by_me','forgiven','gift_given','gift_received')),
  amount_paise  BIGINT CHECK (amount_paise > 0),
  item          TEXT CHECK (item IS NULL OR length(item) <= 100),  -- a gift that was a thing
  occasion      TEXT CHECK (occasion IS NULL OR length(occasion) <= 100),
  on_date       DATE NOT NULL,
  due_on        DATE,
  how           TEXT NOT NULL DEFAULT 'bank' CHECK (how IN ('bank','cash','earlier','other')),
  proposal_id   BIGINT UNIQUE REFERENCES txn_proposal(id),       -- the payment it came from
  entry_id      BIGINT REFERENCES journal_entry(id),
  shared        BOOLEAN NOT NULL DEFAULT false,                  -- a gift from or to the household: every member sees it
  note          TEXT CHECK (note IS NULL OR length(note) <= 300),
  created_by    TEXT NOT NULL CHECK (created_by IN ('source','member','agent')),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (kind LIKE 'gift%' OR (amount_paise IS NOT NULL AND entry_id IS NOT NULL AND person_key IS NOT NULL)),
  CHECK (amount_paise IS NOT NULL OR item IS NOT NULL)
);
CREATE INDEX person_money_member_idx ON person_money (member_id, person_key);
CREATE INDEX person_money_household_idx ON person_money (household_id, kind);

CREATE TABLE loan_nudge (
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  person_key    TEXT NOT NULL,
  direction     TEXT NOT NULL CHECK (direction IN ('lent','borrowed')),
  next_on       DATE NOT NULL,
  sent          INT NOT NULL DEFAULT 0,
  PRIMARY KEY (member_id, person_key, direction)
);

-- A loan or a gift is the member's own; a household gift is everyone's.
ALTER TABLE loan_account ENABLE ROW LEVEL SECURITY;
CREATE POLICY loan_account_own ON loan_account FOR SELECT USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT ON loan_account TO money_app;

ALTER TABLE person_money ENABLE ROW LEVEL SECURITY;
CREATE POLICY person_money_visible ON person_money FOR SELECT USING (household_id = app_household()
  AND (member_id = app_member() OR shared));
GRANT SELECT ON person_money TO money_app;

ALTER TABLE loan_nudge ENABLE ROW LEVEL SECURITY;
CREATE POLICY loan_nudge_own ON loan_nudge FOR SELECT USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT ON loan_nudge TO money_app;

-- Dictation reads loans and gifts with people ("lent Ravi 2,500 cash", "the Mehtas gave 5,100").
ALTER TABLE dictation DROP CONSTRAINT IF EXISTS dictation_intent_check;
ALTER TABLE dictation ADD CONSTRAINT dictation_intent_check
  CHECK (intent IN ('expense','split','float','context','reminder','question','unknown','staff','loan','gift'));

DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '([a-z_]+)', 'g') AS m
    WHERE m[1] NOT IN ('kind', 'any', 'array', 'text', 'check', 'in');
  kinds := kinds || ARRAY['loan_reminder', 'loan_owed', 'loan_found', 'loan_confirm'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ',') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
