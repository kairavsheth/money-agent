-- 009_dictation_floats_bills.sql: P4 dictation and the first family features.
--  * dictation: what was heard, the parsed intent, its status and what it led to (a proposal, a cash
--    float, an obligation, a reminder, an answer, a proposed context)
--  * cash floats: cash one member hands another ("gave Mom ₹5,000 cash"), held in a per-holder float
--    account that the holder's dictated cash spends draw down
--  * household bills with a payer, an expected amount and a cadence; one row per due date
--  * the family deadline calendar (insurance, FD maturities, SIPs, property tax, PUC, ...)
--  * inbox kinds for all of the above

BEGIN;

-- A dictated transaction keeps its transcript as a raw event, like an SMS. Appended to whatever the
-- constraint allows (read in any form, written back as a quoted IN list).
DO $$
DECLARE
  def TEXT;
  vals TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'raw_event'::regclass AND contype = 'c' AND conname = 'raw_event_source_check';
  SELECT array_agg(DISTINCT m[1]) INTO vals FROM regexp_matches(def, '([a-z_]+)', 'g') AS m
    WHERE m[1] NOT IN ('source', 'any', 'array', 'text', 'check', 'in');
  vals := vals || ARRAY['dictation'];
  SELECT array_agg(DISTINCT v ORDER BY v) INTO vals FROM unnest(vals) AS v;
  ALTER TABLE raw_event DROP CONSTRAINT raw_event_source_check;
  EXECUTE 'ALTER TABLE raw_event ADD CONSTRAINT raw_event_source_check CHECK (source IN ('
    || (SELECT string_agg(quote_literal(v), ',') FROM unnest(vals) AS v) || '))';
END $$;

-- ---------------------------------------------------------------------------
-- Dictation
-- ---------------------------------------------------------------------------
ALTER TABLE dictation DROP CONSTRAINT dictation_intent_check;
ALTER TABLE dictation ADD CONSTRAINT dictation_intent_check
  CHECK (intent IN ('expense','split','float','context','reminder','question','unknown'));
ALTER TABLE dictation
  ADD COLUMN client_id     TEXT,                                -- the phone's id: a resend is answered as before
  ADD COLUMN status        TEXT NOT NULL DEFAULT 'received'
                           CHECK (status IN ('received','needs_confirm','done','not_understood','rejected','failed')),
  ADD COLUMN confidence    NUMERIC(4,3) CHECK (confidence BETWEEN 0 AND 1),
  ADD COLUMN parsed_by     TEXT CHECK (parsed_by IN ('parser','model','member')),
  ADD COLUMN result        JSONB NOT NULL DEFAULT '{}',         -- what it did: ids, the answer, why not
  ADD COLUMN raw_event_id  BIGINT REFERENCES raw_event(id),
  ADD COLUMN proposal_id   BIGINT REFERENCES txn_proposal(id),
  ADD COLUMN obligation_id BIGINT REFERENCES obligation(id),
  ADD COLUMN context_id    BIGINT REFERENCES context(id),
  ADD COLUMN decided_at    TIMESTAMPTZ;
CREATE UNIQUE INDEX dictation_client_idx ON dictation (member_id, client_id) WHERE client_id IS NOT NULL;
CREATE INDEX dictation_member_idx ON dictation (household_id, member_id, created_at);

-- ---------------------------------------------------------------------------
-- Cash floats. One open float per holder; a second hand-over tops it up (cash_float_funding).
-- The float account (Assets:Cash:Float:<holder>) is a registry account of kind cash owned by the
-- holder, so the holder's dictated cash spends are ordinary proposals paid from it.
-- ---------------------------------------------------------------------------
CREATE TABLE cash_float (
  id                     BIGSERIAL PRIMARY KEY,
  household_id           BIGINT NOT NULL REFERENCES household(id),
  giver_member_id        BIGINT NOT NULL REFERENCES member(id),     -- who opened it
  holder_member_id       BIGINT NOT NULL REFERENCES member(id),
  registry_id            BIGINT NOT NULL REFERENCES account_registry(id),
  amount_paise           BIGINT NOT NULL CHECK (amount_paise > 0),  -- given so far, top-ups included
  opening_balance_paise  BIGINT NOT NULL DEFAULT 0,                 -- the float account before it opened
  drawn_paise            BIGINT NOT NULL DEFAULT 0,                 -- posted spends, refreshed by Status
  opened_on              DATE NOT NULL,
  status                 TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open','closed')),
  closed_on              DATE,
  close_action           TEXT CHECK (close_action IN ('returned','written_off','settled')),
  close_note             TEXT,
  close_entry_id         BIGINT REFERENCES journal_entry(id),
  low_alerted_at         TIMESTAMPTZ,
  created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (giver_member_id <> holder_member_id)
);
CREATE UNIQUE INDEX cash_float_open_idx ON cash_float (household_id, holder_member_id) WHERE status = 'open';

CREATE TABLE cash_float_funding (
  id                  BIGSERIAL PRIMARY KEY,
  float_id            BIGINT NOT NULL REFERENCES cash_float(id),
  household_id        BIGINT NOT NULL REFERENCES household(id),
  giver_member_id     BIGINT NOT NULL REFERENCES member(id),
  holder_member_id    BIGINT NOT NULL REFERENCES member(id),      -- copied from the float, for RLS
  source_registry_id  BIGINT NOT NULL REFERENCES account_registry(id),
  amount_paise        BIGINT NOT NULL CHECK (amount_paise > 0),
  entry_id            BIGINT NOT NULL REFERENCES journal_entry(id),
  dictation_id        BIGINT REFERENCES dictation(id),
  funded_on           DATE NOT NULL,
  created_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX cash_float_funding_float_idx ON cash_float_funding (float_id);

-- ---------------------------------------------------------------------------
-- Household bills
-- ---------------------------------------------------------------------------
CREATE TABLE household_bill (
  id                    BIGSERIAL PRIMARY KEY,
  household_id          BIGINT NOT NULL REFERENCES household(id),
  kind                  TEXT NOT NULL CHECK (kind IN ('electricity','gas','broadband','maintenance','rent','school_fees','other')),
  name                  TEXT NOT NULL,
  payer_member_id       BIGINT NOT NULL REFERENCES member(id),
  expected_paise        BIGINT CHECK (expected_paise > 0),
  cadence               TEXT NOT NULL CHECK (cadence IN ('monthly','bimonthly','quarterly','yearly')),
  due_day               INT NOT NULL CHECK (due_day BETWEEN 1 AND 31),
  match_words           TEXT[] NOT NULL DEFAULT '{}',               -- merchant / counterparty words
  next_due_on           DATE NOT NULL,
  last_paid_paise       BIGINT,
  last_paid_on          DATE,
  active                BOOLEAN NOT NULL DEFAULT true,
  created_by_member_id  BIGINT NOT NULL REFERENCES member(id),
  created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX household_bill_due_idx ON household_bill (household_id, next_due_on) WHERE active;

-- One row per due date: paid (with the entry that paid it) or missed.
CREATE TABLE bill_cycle (
  bill_id       BIGINT NOT NULL REFERENCES household_bill(id),
  due_on        DATE NOT NULL,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  status        TEXT NOT NULL CHECK (status IN ('paid','missed')),
  entry_id      BIGINT REFERENCES journal_entry(id),
  amount_paise  BIGINT,
  decided_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (bill_id, due_on)
);
CREATE UNIQUE INDEX bill_cycle_entry_idx ON bill_cycle (entry_id) WHERE entry_id IS NOT NULL;

-- ---------------------------------------------------------------------------
-- Family deadline calendar
-- ---------------------------------------------------------------------------
CREATE TABLE family_deadline (
  id                     BIGSERIAL PRIMARY KEY,
  household_id           BIGINT NOT NULL REFERENCES household(id),
  kind                   TEXT NOT NULL CHECK (kind IN ('insurance_renewal','insurance_premium','fd_maturity','sip',
                                                       'property_tax','vehicle_insurance','puc','other')),
  title                  TEXT NOT NULL,
  responsible_member_id  BIGINT NOT NULL REFERENCES member(id),
  due_on                 DATE NOT NULL,                              -- the next occurrence
  recurrence             TEXT NOT NULL DEFAULT 'none'
                         CHECK (recurrence IN ('none','monthly','quarterly','half_yearly','yearly')),
  amount_paise           BIGINT CHECK (amount_paise >= 0),
  notes                  TEXT NOT NULL DEFAULT '',
  status                 TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','done','cancelled')),
  created_by_member_id   BIGINT NOT NULL REFERENCES member(id),
  created_at             TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at             TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX family_deadline_due_idx ON family_deadline (household_id, due_on) WHERE status = 'active';

-- ---------------------------------------------------------------------------
-- Row-level security. Floats are seen by their holder and whoever funded them; bills and deadlines
-- are household-wide (any member may add one; the creator, the payer or responsible member and the
-- admin may change it). Money moves (floats) run on the system role.
-- ---------------------------------------------------------------------------
ALTER TABLE cash_float ENABLE ROW LEVEL SECURITY;
CREATE POLICY cash_float_parties ON cash_float FOR SELECT USING (
  household_id = app_household() AND (holder_member_id = app_member() OR giver_member_id = app_member()
    OR EXISTS (SELECT 1 FROM cash_float_funding f WHERE f.float_id = cash_float.id AND f.giver_member_id = app_member())));
GRANT SELECT ON cash_float TO money_app;

ALTER TABLE cash_float_funding ENABLE ROW LEVEL SECURITY;
CREATE POLICY cash_float_funding_parties ON cash_float_funding FOR SELECT USING (
  household_id = app_household() AND app_member() IN (giver_member_id, holder_member_id));
GRANT SELECT ON cash_float_funding TO money_app;

ALTER TABLE household_bill ENABLE ROW LEVEL SECURITY;
CREATE POLICY household_bill_read ON household_bill FOR SELECT USING (household_id = app_household());
CREATE POLICY household_bill_insert ON household_bill FOR INSERT WITH CHECK (
  household_id = app_household() AND created_by_member_id = app_member());
CREATE POLICY household_bill_update ON household_bill FOR UPDATE USING (
  household_id = app_household()
  AND (created_by_member_id = app_member() OR payer_member_id = app_member() OR app_is_admin()));
GRANT SELECT, INSERT, UPDATE ON household_bill TO money_app;

ALTER TABLE bill_cycle ENABLE ROW LEVEL SECURITY;
CREATE POLICY bill_cycle_read ON bill_cycle FOR SELECT USING (household_id = app_household());
GRANT SELECT ON bill_cycle TO money_app;

ALTER TABLE family_deadline ENABLE ROW LEVEL SECURITY;
CREATE POLICY family_deadline_read ON family_deadline FOR SELECT USING (household_id = app_household());
CREATE POLICY family_deadline_insert ON family_deadline FOR INSERT WITH CHECK (
  household_id = app_household() AND created_by_member_id = app_member());
CREATE POLICY family_deadline_update ON family_deadline FOR UPDATE USING (
  household_id = app_household()
  AND (created_by_member_id = app_member() OR responsible_member_id = app_member() OR app_is_admin()));
GRANT SELECT, INSERT, UPDATE ON family_deadline TO money_app;
GRANT USAGE ON SEQUENCE household_bill_id_seq, family_deadline_id_seq TO money_app;

-- Inbox kinds: a dictated reminder, a float running low, a bill due / missed / dearer than last time,
-- a family deadline coming up. Appended to whatever the constraint allows.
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
  kinds := kinds || ARRAY['dictation_reminder','float_low','bill_due','bill_missed','bill_jump','deadline_due'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  -- Written back as a quoted IN list, the form every other migration can read.
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ',') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
