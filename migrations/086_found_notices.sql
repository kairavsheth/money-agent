-- 086_found_notices.sql: bills and deadlines read from email, SMS and payment history (H1).
--
-- Package found reads every new SMS, notification and email once (found_scan is its cursor) in code,
-- never a model: a bill notice (biller, amount due, due date) or a deadline notice (premium due,
-- policy renewal, FD maturity, property tax, PUC, fee last date, SIP date). Each is a found_notice.
-- One that names a bill or deadline the household already tracks updates it; a new one asks the
-- member whose mailbox or phone got it who pays (bill_found / deadline_found cards). Recurring
-- payments to known billers with no bill tracked are found the same way (ref 'pay:<biller>').
-- "Not ours" is remembered per biller or issuer (found_ignore).

BEGIN;

CREATE TABLE found_notice (
  id             BIGSERIAL PRIMARY KEY,
  household_id   BIGINT NOT NULL REFERENCES household(id),
  member_id      BIGINT NOT NULL REFERENCES member(id),     -- whose mailbox, phone or account it came from
  ref            TEXT NOT NULL,                             -- 'raw:<raw_event_id>' | 'pay:<biller_key>:<account_ref>'
  raw_event_id   BIGINT REFERENCES raw_event(id),
  entry_id       BIGINT REFERENCES journal_entry(id),       -- the payment a 'pay:' notice was found from
  what           TEXT NOT NULL CHECK (what IN ('bill','deadline')),
  kind           TEXT NOT NULL,                             -- household_bill.kind or family_deadline.kind
  key            TEXT NOT NULL,                             -- biller_key / found_key without account_ref
  account_ref    TEXT NOT NULL DEFAULT '',
  label          TEXT NOT NULL,                             -- "Tata Power electricity"
  amount_paise   BIGINT CHECK (amount_paise > 0),
  due_on         DATE,
  status         TEXT NOT NULL DEFAULT 'asked' CHECK (status IN ('asked','linked','ignored','stale')),
  bill_id        BIGINT REFERENCES household_bill(id),
  deadline_id    BIGINT REFERENCES family_deadline(id),
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  decided_at     TIMESTAMPTZ,
  UNIQUE (household_id, ref)
);
CREATE INDEX found_notice_open_idx ON found_notice (household_id, what, key, account_ref) WHERE status = 'asked';

CREATE TABLE found_scan (
  household_id       BIGINT PRIMARY KEY REFERENCES household(id),
  last_raw_event_id  BIGINT NOT NULL DEFAULT 0,
  pay_scanned_on     DATE,                                  -- payments are looked at once a day
  updated_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE found_ignore (
  household_id  BIGINT NOT NULL REFERENCES household(id),
  what          TEXT NOT NULL CHECK (what IN ('bill','deadline')),
  key           TEXT NOT NULL,
  account_ref   TEXT NOT NULL DEFAULT '',
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (household_id, what, key, account_ref)
);

ALTER TABLE found_notice ENABLE ROW LEVEL SECURITY;
CREATE POLICY found_notice_read ON found_notice FOR SELECT USING (household_id = app_household());
GRANT SELECT ON found_notice TO money_app;

-- Inbox kinds: new cards (added to whatever kinds exist, so parallel migrations compose).
DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '([a-z_]+)', 'g') AS m
    WHERE m[1] NOT IN ('kind', 'any', 'array', 'text', 'check', 'in');
  kinds := kinds || ARRAY['bill_found','deadline_found'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ',') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
