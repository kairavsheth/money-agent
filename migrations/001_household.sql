-- 001_household.sql: P0 foundation on top of schema.sql.
--  * household, members, invites and phones
--  * account registry, access and settlement policies
--  * the three facts per transaction (txn_attribution)
--  * the spec's data-model tables (contacts, places, contexts, bookings, obligations, nudges, dictation)
--  * P0 operational tables: balance assertions, inbox items, jobs for /tick, Splitwise connections,
--    statement imports and books-check runs
--  * household scoping of the baseline tables, and row-level security
--
-- Roles. The role that runs migrations owns every table and is not subject to row-level security
-- (no FORCE), so system jobs (/tick, nightly books check, imports run by the backend itself) use it.
-- Phone requests use a login role that is a member of `money_app`; every policy below applies to it,
-- keyed on two session settings that the backend sets per request:
--   app.household_id, app.member_id
-- Global reference data (tax rules, instruments, parser templates, gate policy) is not household data
-- and stays unscoped.

BEGIN;

-- ---------------------------------------------------------------------------
-- 1. Household, members, invites, phones
-- ---------------------------------------------------------------------------
CREATE TABLE household (
  id          BIGSERIAL PRIMARY KEY,
  name        TEXT NOT NULL,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE member (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  display_name  TEXT NOT NULL,
  role          TEXT NOT NULL CHECK (role IN ('admin','member')),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (household_id, display_name),
  UNIQUE (household_id, id)
);

-- One-time codes. A code either creates a new member (display_name + role) or adds a phone
-- for an existing member (member_id). Only the hash is stored.
CREATE TABLE invite (
  id                    BIGSERIAL PRIMARY KEY,
  household_id          BIGINT NOT NULL REFERENCES household(id),
  code_sha256           TEXT NOT NULL UNIQUE,
  member_id             BIGINT REFERENCES member(id),
  display_name          TEXT,
  role                  TEXT CHECK (role IN ('admin','member')),
  created_by_member_id  BIGINT REFERENCES member(id),
  expires_at            TIMESTAMPTZ NOT NULL,
  used_at               TIMESTAMPTZ,
  used_by_device_id     BIGINT,
  created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (member_id IS NOT NULL OR (display_name IS NOT NULL AND role IS NOT NULL))
);

-- Replaces the spec's `device`: each phone is bound to exactly one member.
CREATE TABLE member_device (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  label         TEXT NOT NULL DEFAULT '',
  public_key    BYTEA NOT NULL UNIQUE CHECK (length(public_key) = 32),   -- Ed25519
  fcm_token     TEXT,
  last_sync_at  TIMESTAMPTZ,
  last_heartbeat_at TIMESTAMPTZ,
  revoked_at    TIMESTAMPTZ,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE invite ADD FOREIGN KEY (used_by_device_id) REFERENCES member_device(id);

-- ---------------------------------------------------------------------------
-- 2. Household scoping of the baseline tables (all empty when this runs)
-- ---------------------------------------------------------------------------
ALTER TABLE raw_event
  ADD COLUMN household_id BIGINT NOT NULL REFERENCES household(id),
  ADD COLUMN member_id    BIGINT REFERENCES member(id);          -- whose phone or connection it came from
ALTER TABLE raw_event DROP CONSTRAINT raw_event_source_check;
ALTER TABLE raw_event ADD CONSTRAINT raw_event_source_check
  CHECK (source IN ('sms','notification','gmail','email','splitwise','pdf','csv','manual'));
ALTER TABLE raw_event DROP CONSTRAINT raw_event_source_source_ref_key;
ALTER TABLE raw_event ADD CONSTRAINT raw_event_source_ref_key UNIQUE (household_id, source, source_ref);

ALTER TABLE sync_cursor
  ADD COLUMN scope TEXT NOT NULL DEFAULT '',                       -- e.g. 'member:3'
  ADD COLUMN household_id BIGINT REFERENCES household(id);
ALTER TABLE sync_cursor DROP CONSTRAINT sync_cursor_pkey;
ALTER TABLE sync_cursor ADD PRIMARY KEY (source, scope);

-- Ledger accounts. Names are valid Beancount account names, so the nightly export needs no mangling.
ALTER TABLE account
  ADD COLUMN household_id    BIGINT NOT NULL REFERENCES household(id),
  ADD COLUMN owner_member_id BIGINT REFERENCES member(id),         -- NULL: household-level (categories, family pool)
  ADD COLUMN system_key      TEXT;                                 -- 'family_pool', 'uncategorized:expense', ...
ALTER TABLE account DROP CONSTRAINT account_name_key;
ALTER TABLE account ADD CONSTRAINT account_name_key UNIQUE (household_id, name);
ALTER TABLE account ADD CONSTRAINT account_system_key UNIQUE (household_id, system_key);
ALTER TABLE account ADD CONSTRAINT account_name_beancount
  CHECK (name ~ '^(Assets|Liabilities|Equity|Income|Expenses)(:[A-Z0-9][A-Za-z0-9-]*)+$');
ALTER TABLE account ADD CONSTRAINT account_kind_matches_name CHECK (
  (kind = 'asset'     AND name LIKE 'Assets:%') OR
  (kind = 'liability' AND name LIKE 'Liabilities:%') OR
  (kind = 'equity'    AND name LIKE 'Equity:%') OR
  (kind = 'income'    AND name LIKE 'Income:%') OR
  (kind = 'expense'   AND name LIKE 'Expenses:%'));

ALTER TABLE journal_entry ADD COLUMN household_id BIGINT NOT NULL REFERENCES household(id);
CREATE INDEX journal_entry_household_idx ON journal_entry (household_id, entry_date);

ALTER TABLE txn_proposal
  ADD COLUMN household_id BIGINT NOT NULL REFERENCES household(id),
  ADD COLUMN member_id    BIGINT REFERENCES member(id);
ALTER TABLE txn_proposal DROP CONSTRAINT txn_proposal_dedupe_key_key;
ALTER TABLE txn_proposal ADD CONSTRAINT txn_proposal_dedupe_key UNIQUE (household_id, dedupe_key);

ALTER TABLE merchant_memory ADD COLUMN household_id BIGINT NOT NULL REFERENCES household(id);
ALTER TABLE merchant_memory DROP CONSTRAINT merchant_memory_pkey;
ALTER TABLE merchant_memory ADD PRIMARY KEY (household_id, merchant_key);

-- Each member links their own Splitwise, so people and links are per member.
ALTER TABLE splitwise_person
  ADD COLUMN household_id BIGINT NOT NULL REFERENCES household(id),
  ADD COLUMN member_id    BIGINT NOT NULL REFERENCES member(id);
ALTER TABLE splitwise_person DROP CONSTRAINT splitwise_person_splitwise_user_id_key;
ALTER TABLE splitwise_person ADD CONSTRAINT splitwise_person_member_user UNIQUE (member_id, splitwise_user_id);

ALTER TABLE splitwise_link
  ADD COLUMN household_id BIGINT NOT NULL REFERENCES household(id),
  ADD COLUMN member_id    BIGINT NOT NULL REFERENCES member(id),
  ADD COLUMN raw_event_id BIGINT REFERENCES raw_event(id),
  ADD COLUMN currency     CHAR(3) NOT NULL DEFAULT 'INR';
ALTER TABLE splitwise_link DROP CONSTRAINT splitwise_link_splitwise_expense_id_key;
ALTER TABLE splitwise_link ADD CONSTRAINT splitwise_link_member_expense UNIQUE (member_id, splitwise_expense_id);

-- Tax is per legal owner.
ALTER TABLE lot
  ADD COLUMN household_id    BIGINT NOT NULL REFERENCES household(id),
  ADD COLUMN owner_member_id BIGINT NOT NULL REFERENCES member(id);
ALTER TABLE disposal ADD COLUMN household_id BIGINT NOT NULL REFERENCES household(id);
ALTER TABLE tax_run
  ADD COLUMN household_id BIGINT NOT NULL REFERENCES household(id),
  ADD COLUMN member_id    BIGINT NOT NULL REFERENCES member(id);
ALTER TABLE agent_log ADD COLUMN household_id BIGINT REFERENCES household(id);

-- ---------------------------------------------------------------------------
-- 3. Account registry, access, settlement policies, attribution
-- ---------------------------------------------------------------------------
CREATE TABLE account_registry (
  id                     BIGSERIAL PRIMARY KEY,
  household_id           BIGINT NOT NULL REFERENCES household(id),
  account_id             BIGINT NOT NULL UNIQUE REFERENCES account(id),   -- its ledger account
  kind                   TEXT NOT NULL CHECK (kind IN ('bank','card','upi','wallet','demat','cash','loan','other')),
  institution            TEXT NOT NULL DEFAULT '',
  last4                  TEXT CHECK (last4 ~ '^[0-9]{4}$'),
  vpa                    TEXT,
  sender_ids             TEXT[] NOT NULL DEFAULT '{}',     -- SMS sender IDs / app packages that report it
  legal_owner_member_id  BIGINT NOT NULL REFERENCES member(id),          -- decides tax
  purpose                TEXT NOT NULL DEFAULT 'personal'
                         CHECK (purpose IN ('personal','family','savings','investment','business')),
  spend_default          TEXT NOT NULL DEFAULT 'owner' CHECK (spend_default IN ('owner','family')),
  visibility             TEXT NOT NULL DEFAULT 'private' CHECK (visibility IN ('private','household','members')),
  is_family_account      BOOLEAN NOT NULL DEFAULT false,   -- backs the family pool
  created_at             TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX account_registry_last4_idx
  ON account_registry (household_id, kind, institution, last4) WHERE last4 IS NOT NULL;

-- Managers get bills and "who made this?"; users spend from it; viewers only see it
-- (visibility = 'members'). The legal owner always has full access.
CREATE TABLE account_access (
  registry_id  BIGINT NOT NULL REFERENCES account_registry(id),
  member_id    BIGINT NOT NULL REFERENCES member(id),
  role         TEXT NOT NULL CHECK (role IN ('manager','user','viewer')),
  PRIMARY KEY (registry_id, member_id, role)
);

CREATE TABLE settlement_policy (
  registry_id  BIGINT NOT NULL REFERENCES account_registry(id),
  member_id    BIGINT NOT NULL REFERENCES member(id),
  mode         TEXT NOT NULL CHECK (mode IN ('reimburse','allowance','family')),
  updated_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (registry_id, member_id)
);

-- The three facts. Mutable: answers arrive after the entry is posted. Balances between members are
-- derived from these rows plus settlement_policy, never posted by hand.
CREATE TABLE txn_attribution (
  entry_id              BIGINT PRIMARY KEY REFERENCES journal_entry(id),
  household_id          BIGINT NOT NULL REFERENCES household(id),
  paid_from_registry_id BIGINT NOT NULL REFERENCES account_registry(id),
  spent_by_member_id    BIGINT REFERENCES member(id),
  spent_for             TEXT CHECK (spent_for IN ('member','family','shared')),
  spent_for_member_id   BIGINT REFERENCES member(id),
  inferred              JSONB NOT NULL DEFAULT '{}',      -- which signal filled each fact
  asked_member_id       BIGINT REFERENCES member(id),
  asked_at              TIMESTAMPTZ,
  answered_at           TIMESTAMPTZ,
  CHECK (spent_for IS DISTINCT FROM 'member' OR spent_for_member_id IS NOT NULL)
);

-- ---------------------------------------------------------------------------
-- 4. Spec data-model tables (used from P1 onward; created now so migration 001 is the whole model)
-- ---------------------------------------------------------------------------
CREATE TABLE contact (
  id                 BIGSERIAL PRIMARY KEY,
  household_id       BIGINT NOT NULL REFERENCES household(id),
  member_id          BIGINT NOT NULL REFERENCES member(id),           -- whose phone linked it
  name               TEXT NOT NULL,
  phone_sha256       TEXT,                                            -- never the number itself
  splitwise_user_id  BIGINT,
  notes              JSONB NOT NULL DEFAULT '{}',                     -- what the agent learned
  created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (member_id, phone_sha256)
);

CREATE TABLE contact_vpa (
  id            BIGSERIAL PRIMARY KEY,
  contact_id    BIGINT NOT NULL REFERENCES contact(id),
  vpa           TEXT NOT NULL,
  learned_from  TEXT NOT NULL CHECK (learned_from IN ('sms','notification','splitwise','manual')),
  raw_event_id  BIGINT REFERENCES raw_event(id),
  confirmed     BOOLEAN NOT NULL DEFAULT false,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (contact_id, vpa)
);

CREATE TABLE place (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  label         TEXT,                                   -- 'home', 'campus', 'Goa'
  city          TEXT,
  center_lat    NUMERIC(7,4),                           -- cluster centre, ~10 m; raw coordinates are never stored
  center_lon    NUMERIC(7,4),
  radius_m      INT,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE context (
  id                    BIGSERIAL PRIMARY KEY,
  household_id          BIGINT NOT NULL REFERENCES household(id),
  kind                  TEXT NOT NULL CHECK (kind IN ('trip','event','club','project')),
  name                  TEXT NOT NULL,
  starts_on             DATE,
  ends_on               DATE,
  status                TEXT NOT NULL DEFAULT 'proposed' CHECK (status IN ('proposed','active','closed','rejected')),
  splitwise_group_id    BIGINT,
  budget_paise          BIGINT CHECK (budget_paise >= 0),
  reimbursable          BOOLEAN NOT NULL DEFAULT false,
  reimbursed_by         TEXT,
  proposed_from         TEXT CHECK (proposed_from IN ('booking','splitwise_group','calendar','location','dictation','manual')),
  created_by_member_id  BIGINT REFERENCES member(id),
  created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (ends_on IS NULL OR starts_on IS NULL OR ends_on >= starts_on)
);

CREATE TABLE context_member (
  id          BIGSERIAL PRIMARY KEY,
  context_id  BIGINT NOT NULL REFERENCES context(id),
  member_id   BIGINT REFERENCES member(id),
  contact_id  BIGINT REFERENCES contact(id),
  CHECK (num_nonnulls(member_id, contact_id) = 1)
);

CREATE TABLE context_place (
  context_id  BIGINT NOT NULL REFERENCES context(id),
  place_id    BIGINT NOT NULL REFERENCES place(id),
  PRIMARY KEY (context_id, place_id)
);

CREATE TABLE txn_context (
  entry_id          BIGINT PRIMARY KEY REFERENCES journal_entry(id),
  context_id        BIGINT NOT NULL REFERENCES context(id),
  set_by            TEXT NOT NULL CHECK (set_by IN ('agent','user')),
  set_by_member_id  BIGINT REFERENCES member(id),
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE booking (
  id                  BIGSERIAL PRIMARY KEY,
  household_id        BIGINT NOT NULL REFERENCES household(id),
  member_id           BIGINT REFERENCES member(id),
  raw_event_id        BIGINT REFERENCES raw_event(id),
  kind                TEXT NOT NULL CHECK (kind IN ('flight','train','bus','hotel','event','other')),
  provider            TEXT,
  pnr                 TEXT,
  starts_on           DATE,
  ends_on             DATE,
  origin              TEXT,
  destination         TEXT,
  amount_paise        BIGINT,
  cancellation_terms  TEXT,
  status              TEXT NOT NULL DEFAULT 'booked' CHECK (status IN ('booked','cancelled','completed')),
  context_id          BIGINT REFERENCES context(id),
  created_at          TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE obligation (
  id                   BIGSERIAL PRIMARY KEY,
  household_id         BIGINT NOT NULL REFERENCES household(id),
  member_id            BIGINT REFERENCES member(id),           -- who is nudged about it
  kind                 TEXT NOT NULL CHECK (kind IN ('refund','card_bill','settlement','reimbursement','subscription','return_window')),
  expected_paise       BIGINT CHECK (expected_paise >= 0),
  due_from             DATE,
  due_by               DATE,
  counterparty         TEXT,
  contact_id           BIGINT REFERENCES contact(id),
  matcher              JSONB NOT NULL DEFAULT '{}',
  status               TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open','escalated','closed','cancelled')),
  escalation           JSONB NOT NULL DEFAULT '{}',
  opened_by            TEXT NOT NULL CHECK (opened_by IN ('system','agent','user')),
  source_raw_event_id  BIGINT REFERENCES raw_event(id),
  created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
  closed_at            TIMESTAMPTZ
);

CREATE TABLE obligation_match (
  id                    BIGSERIAL PRIMARY KEY,
  obligation_id         BIGINT NOT NULL REFERENCES obligation(id),
  entry_id              BIGINT REFERENCES journal_entry(id),
  splitwise_expense_id  BIGINT,
  score                 NUMERIC(4,3),
  matched_by            TEXT NOT NULL CHECK (matched_by IN ('auto','user')),
  created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (num_nonnulls(entry_id, splitwise_expense_id) >= 1)
);

CREATE TABLE nudge (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  kind          TEXT NOT NULL,                     -- 'details', 'who_made_this', 'bill_due', ...
  entry_id      BIGINT REFERENCES journal_entry(id),
  proposal_id   BIGINT REFERENCES txn_proposal(id),
  payload       JSONB NOT NULL DEFAULT '{}',
  status        TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','answered','digested','expired')),
  sent_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  answered_at   TIMESTAMPTZ,
  answer        JSONB
);

CREATE TABLE dictation (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  audio_ref     TEXT,                              -- R2 object key
  transcript    TEXT,
  intent        TEXT CHECK (intent IN ('expense','context','reminder','question','unknown')),
  parsed        JSONB,
  outcome       TEXT,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ---------------------------------------------------------------------------
-- 5. P0 operational tables
-- ---------------------------------------------------------------------------
-- Closing balance at the END of as_of, from a statement or an alert. A gap opens a
-- 'missing_transaction' inbox item; nothing is auto-fixed.
CREATE TABLE balance_assertion (
  id             BIGSERIAL PRIMARY KEY,
  household_id   BIGINT NOT NULL REFERENCES household(id),
  account_id     BIGINT NOT NULL REFERENCES account(id),
  as_of          DATE NOT NULL,
  balance_paise  BIGINT NOT NULL,                  -- ledger sign: liabilities are negative
  source         TEXT NOT NULL CHECK (source IN ('statement','alert','manual')),
  raw_event_id   BIGINT REFERENCES raw_event(id),
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (account_id, as_of, balance_paise)
);
CREATE TRIGGER balance_assertion_immutable BEFORE UPDATE OR DELETE ON balance_assertion
  FOR EACH ROW EXECUTE FUNCTION forbid_mutation();

-- Things a person has to look at. member_id NULL means the household admin.
CREATE TABLE inbox_item (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT REFERENCES member(id),
  kind          TEXT NOT NULL CHECK (kind IN ('missing_transaction','books_mismatch','registry_prompt',
                                              'splitwise_mismatch','unsupported_currency','sync_error')),
  dedupe_key    TEXT NOT NULL,
  title         TEXT NOT NULL,
  payload       JSONB NOT NULL DEFAULT '{}',
  status        TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open','resolved','dismissed')),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  resolved_at   TIMESTAMPTZ,
  UNIQUE (household_id, dedupe_key)
);

CREATE TABLE splitwise_connection (
  id                 BIGSERIAL PRIMARY KEY,
  household_id       BIGINT NOT NULL REFERENCES household(id),
  member_id          BIGINT NOT NULL UNIQUE REFERENCES member(id),
  splitwise_user_id  BIGINT NOT NULL,
  token_env          TEXT NOT NULL,    -- name of the env var (a Cloud Run secret) holding the API key; never the key
  created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_synced_at     TIMESTAMPTZ
);

CREATE TABLE statement_import (
  id                     BIGSERIAL PRIMARY KEY,
  household_id           BIGINT NOT NULL REFERENCES household(id),
  registry_id            BIGINT NOT NULL REFERENCES account_registry(id),
  raw_event_id           BIGINT NOT NULL REFERENCES raw_event(id),     -- the file
  profile                TEXT NOT NULL,
  period_from            DATE,
  period_to              DATE,
  rows_total             INT NOT NULL,
  rows_new               INT NOT NULL,
  imported_by_member_id  BIGINT REFERENCES member(id),
  imported_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- /tick work queue: one row per recurring job, leased with SELECT ... FOR UPDATE SKIP LOCKED.
CREATE TABLE job (
  id            BIGSERIAL PRIMARY KEY,
  kind          TEXT NOT NULL,                  -- 'splitwise_poll', 'books_check', 'backup'
  household_id  BIGINT REFERENCES household(id),
  scope         TEXT NOT NULL DEFAULT '',
  next_run_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  last_run_at   TIMESTAMPTZ,
  last_ok       BOOLEAN,
  last_error    TEXT,
  runs          INT NOT NULL DEFAULT 0,
  UNIQUE (kind, household_id, scope)
);
CREATE INDEX job_due_idx ON job (next_run_at);

CREATE TABLE books_check_run (
  id             BIGSERIAL PRIMARY KEY,
  household_id   BIGINT NOT NULL REFERENCES household(id),
  scope          TEXT NOT NULL,                  -- 'household' or 'member:<id>'
  ran_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
  file_sha256    TEXT NOT NULL,
  object_key     TEXT,
  bean_errors    INT NOT NULL,
  mismatches     INT NOT NULL,
  report         JSONB NOT NULL
);

-- ---------------------------------------------------------------------------
-- 6. Row-level security
-- ---------------------------------------------------------------------------
CREATE FUNCTION app_household() RETURNS BIGINT LANGUAGE sql STABLE AS $$
  SELECT NULLIF(current_setting('app.household_id', true), '')::BIGINT
$$;
CREATE FUNCTION app_member() RETURNS BIGINT LANGUAGE sql STABLE AS $$
  SELECT NULLIF(current_setting('app.member_id', true), '')::BIGINT
$$;

-- The helpers below are SECURITY DEFINER so they read the tables without recursing into the
-- policies that call them. They only ever answer "may the current member see X".
CREATE FUNCTION app_is_admin() RETURNS BOOLEAN LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = public AS $$
  SELECT EXISTS (SELECT 1 FROM member m
                 WHERE m.id = app_member() AND m.household_id = app_household() AND m.role = 'admin')
$$;

CREATE FUNCTION can_see_registry(p_id BIGINT) RETURNS BOOLEAN LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = public AS $$
  SELECT EXISTS (
    SELECT 1 FROM account_registry r
    WHERE r.id = p_id AND r.household_id = app_household()
      AND (r.legal_owner_member_id = app_member()
           OR r.visibility = 'household'
           OR EXISTS (SELECT 1 FROM account_access a WHERE a.registry_id = r.id AND a.member_id = app_member())))
$$;

-- A ledger account is restricted when it is a registered financial account or belongs to one member.
CREATE FUNCTION account_restricted(p_id BIGINT) RETURNS BOOLEAN LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = public AS $$
  SELECT EXISTS (SELECT 1 FROM account_registry r WHERE r.account_id = p_id)
      OR EXISTS (SELECT 1 FROM account a WHERE a.id = p_id AND a.owner_member_id IS NOT NULL)
$$;

CREATE FUNCTION can_see_account(p_id BIGINT) RETURNS BOOLEAN LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = public AS $$
  SELECT EXISTS (
    SELECT 1 FROM account a
    LEFT JOIN account_registry r ON r.account_id = a.id
    WHERE a.id = p_id AND a.household_id = app_household()
      AND CASE WHEN r.id IS NOT NULL THEN can_see_registry(r.id)
               WHEN a.owner_member_id IS NOT NULL THEN a.owner_member_id = app_member()
               ELSE true END)
$$;

-- An entry is visible when the member paid, spent or benefited (attribution), when it touches a
-- restricted account the member can see, or when it touches no restricted account at all.
CREATE FUNCTION can_see_entry(p_id BIGINT) RETURNS BOOLEAN LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = public AS $$
  SELECT EXISTS (SELECT 1 FROM journal_entry e WHERE e.id = p_id AND e.household_id = app_household())
     AND (
       EXISTS (SELECT 1 FROM txn_attribution t WHERE t.entry_id = p_id
               AND app_member() IN (t.spent_by_member_id, t.spent_for_member_id))
       OR EXISTS (SELECT 1 FROM posting p WHERE p.entry_id = p_id
                  AND account_restricted(p.account_id) AND can_see_account(p.account_id))
       OR NOT EXISTS (SELECT 1 FROM posting p WHERE p.entry_id = p_id AND account_restricted(p.account_id)))
$$;

DO $$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'money_app') THEN
    CREATE ROLE money_app NOLOGIN;
  END IF;
END $$;
GRANT USAGE ON SCHEMA public TO money_app;
GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO money_app;
GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA public TO money_app;

-- Household-wide reads.
ALTER TABLE household ENABLE ROW LEVEL SECURITY;
CREATE POLICY household_self ON household FOR SELECT USING (id = app_household());
GRANT SELECT ON household TO money_app;

ALTER TABLE member ENABLE ROW LEVEL SECURITY;
CREATE POLICY member_household ON member FOR SELECT USING (household_id = app_household());
CREATE POLICY member_admin_insert ON member FOR INSERT WITH CHECK (household_id = app_household() AND app_is_admin());
GRANT SELECT, INSERT ON member TO money_app;

ALTER TABLE invite ENABLE ROW LEVEL SECURITY;
CREATE POLICY invite_admin ON invite USING (household_id = app_household() AND app_is_admin());
CREATE POLICY invite_own_phone ON invite FOR INSERT
  WITH CHECK (household_id = app_household() AND member_id = app_member());
GRANT SELECT, INSERT ON invite TO money_app;

ALTER TABLE member_device ENABLE ROW LEVEL SECURITY;
CREATE POLICY member_device_own ON member_device USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT, UPDATE ON member_device TO money_app;

-- Ledger.
ALTER TABLE account ENABLE ROW LEVEL SECURITY;
CREATE POLICY account_read ON account FOR SELECT USING (
  household_id = app_household()
  AND (can_see_account(id)
       OR EXISTS (SELECT 1 FROM posting p WHERE p.account_id = account.id AND can_see_entry(p.entry_id))));
CREATE POLICY account_insert ON account FOR INSERT WITH CHECK (
  household_id = app_household() AND (owner_member_id IS NULL OR owner_member_id = app_member()));
GRANT SELECT, INSERT ON account TO money_app;

ALTER TABLE journal_entry ENABLE ROW LEVEL SECURITY;
CREATE POLICY journal_entry_read ON journal_entry FOR SELECT USING (household_id = app_household() AND can_see_entry(id));
CREATE POLICY journal_entry_insert ON journal_entry FOR INSERT WITH CHECK (household_id = app_household());
GRANT SELECT, INSERT ON journal_entry TO money_app;

ALTER TABLE posting ENABLE ROW LEVEL SECURITY;
CREATE POLICY posting_read ON posting FOR SELECT USING (can_see_entry(entry_id));
CREATE POLICY posting_insert ON posting FOR INSERT WITH CHECK (can_see_account(account_id));
GRANT SELECT, INSERT ON posting TO money_app;

ALTER TABLE txn_attribution ENABLE ROW LEVEL SECURITY;
CREATE POLICY txn_attribution_read ON txn_attribution USING (household_id = app_household() AND can_see_entry(entry_id));
GRANT SELECT, INSERT, UPDATE ON txn_attribution TO money_app;

ALTER TABLE raw_event ENABLE ROW LEVEL SECURITY;
CREATE POLICY raw_event_read ON raw_event FOR SELECT USING (
  household_id = app_household()
  AND (member_id = app_member()
       OR EXISTS (SELECT 1 FROM journal_entry e WHERE e.raw_event_id = raw_event.id AND can_see_entry(e.id))));
CREATE POLICY raw_event_insert ON raw_event FOR INSERT WITH CHECK (household_id = app_household() AND member_id = app_member());
GRANT SELECT, INSERT ON raw_event TO money_app;

ALTER TABLE balance_assertion ENABLE ROW LEVEL SECURITY;
CREATE POLICY balance_assertion_rw ON balance_assertion USING (household_id = app_household() AND can_see_account(account_id));
GRANT SELECT, INSERT ON balance_assertion TO money_app;

-- Registry.
ALTER TABLE account_registry ENABLE ROW LEVEL SECURITY;
CREATE POLICY account_registry_read ON account_registry FOR SELECT USING (household_id = app_household() AND can_see_registry(id));
-- Members register their own accounts; the admin may register an account for anyone.
CREATE POLICY account_registry_insert ON account_registry FOR INSERT WITH CHECK (
  household_id = app_household() AND (legal_owner_member_id = app_member() OR app_is_admin()));
CREATE POLICY account_registry_update ON account_registry FOR UPDATE USING (
  household_id = app_household() AND (legal_owner_member_id = app_member() OR app_is_admin()));
GRANT SELECT, INSERT, UPDATE ON account_registry TO money_app;

CREATE FUNCTION can_manage_registry(p_id BIGINT) RETURNS BOOLEAN LANGUAGE sql STABLE SECURITY DEFINER
SET search_path = public AS $$
  SELECT EXISTS (SELECT 1 FROM account_registry r WHERE r.id = p_id AND r.household_id = app_household()
                 AND (r.legal_owner_member_id = app_member() OR app_is_admin()
                      OR EXISTS (SELECT 1 FROM account_access a WHERE a.registry_id = r.id
                                 AND a.member_id = app_member() AND a.role = 'manager')))
$$;
GRANT EXECUTE ON FUNCTION can_manage_registry(BIGINT) TO money_app;

ALTER TABLE account_access ENABLE ROW LEVEL SECURITY;
CREATE POLICY account_access_read ON account_access FOR SELECT USING (can_see_registry(registry_id));
CREATE POLICY account_access_write ON account_access FOR INSERT WITH CHECK (can_manage_registry(registry_id));
CREATE POLICY account_access_delete ON account_access FOR DELETE USING (can_manage_registry(registry_id));
GRANT SELECT, INSERT, DELETE ON account_access TO money_app;

ALTER TABLE settlement_policy ENABLE ROW LEVEL SECURITY;
CREATE POLICY settlement_policy_read ON settlement_policy FOR SELECT USING (can_see_registry(registry_id));
CREATE POLICY settlement_policy_insert ON settlement_policy FOR INSERT WITH CHECK (can_manage_registry(registry_id));
CREATE POLICY settlement_policy_update ON settlement_policy FOR UPDATE USING (can_manage_registry(registry_id));
GRANT SELECT, INSERT, UPDATE ON settlement_policy TO money_app;

-- Member-owned rows.
ALTER TABLE contact ENABLE ROW LEVEL SECURITY;
CREATE POLICY contact_own ON contact USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT, INSERT, UPDATE ON contact TO money_app;

ALTER TABLE contact_vpa ENABLE ROW LEVEL SECURITY;
CREATE POLICY contact_vpa_own ON contact_vpa USING (
  EXISTS (SELECT 1 FROM contact c WHERE c.id = contact_vpa.contact_id AND c.member_id = app_member()));
GRANT SELECT, INSERT, UPDATE ON contact_vpa TO money_app;

ALTER TABLE nudge ENABLE ROW LEVEL SECURITY;
CREATE POLICY nudge_own ON nudge USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT, UPDATE ON nudge TO money_app;

ALTER TABLE dictation ENABLE ROW LEVEL SECURITY;
CREATE POLICY dictation_own ON dictation USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT, INSERT ON dictation TO money_app;

ALTER TABLE txn_proposal ENABLE ROW LEVEL SECURITY;
CREATE POLICY txn_proposal_own ON txn_proposal USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT, INSERT, UPDATE ON txn_proposal TO money_app;

ALTER TABLE booking ENABLE ROW LEVEL SECURITY;
CREATE POLICY booking_own ON booking USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT, INSERT, UPDATE ON booking TO money_app;

ALTER TABLE splitwise_person ENABLE ROW LEVEL SECURITY;
CREATE POLICY splitwise_person_own ON splitwise_person USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT ON splitwise_person TO money_app;

ALTER TABLE splitwise_link ENABLE ROW LEVEL SECURITY;
CREATE POLICY splitwise_link_own ON splitwise_link USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT ON splitwise_link TO money_app;

ALTER TABLE splitwise_connection ENABLE ROW LEVEL SECURITY;
CREATE POLICY splitwise_connection_own ON splitwise_connection USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT ON splitwise_connection TO money_app;

ALTER TABLE lot ENABLE ROW LEVEL SECURITY;
CREATE POLICY lot_owner ON lot USING (household_id = app_household() AND owner_member_id = app_member());
GRANT SELECT ON lot TO money_app;

ALTER TABLE disposal ENABLE ROW LEVEL SECURITY;
CREATE POLICY disposal_owner ON disposal USING (
  household_id = app_household()
  AND EXISTS (SELECT 1 FROM lot l WHERE l.id = disposal.lot_id AND l.owner_member_id = app_member()));
GRANT SELECT ON disposal TO money_app;

ALTER TABLE tax_run ENABLE ROW LEVEL SECURITY;
CREATE POLICY tax_run_owner ON tax_run USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT ON tax_run TO money_app;

ALTER TABLE merchant_memory ENABLE ROW LEVEL SECURITY;
CREATE POLICY merchant_memory_household ON merchant_memory USING (household_id = app_household());
GRANT SELECT ON merchant_memory TO money_app;

-- Household-wide context and obligations; an obligation with a member is that member's.
ALTER TABLE place ENABLE ROW LEVEL SECURITY;
CREATE POLICY place_household ON place USING (household_id = app_household());
GRANT SELECT, INSERT ON place TO money_app;

ALTER TABLE context ENABLE ROW LEVEL SECURITY;
CREATE POLICY context_household ON context USING (household_id = app_household());
GRANT SELECT, INSERT, UPDATE ON context TO money_app;

ALTER TABLE context_member ENABLE ROW LEVEL SECURITY;
CREATE POLICY context_member_household ON context_member USING (
  EXISTS (SELECT 1 FROM context c WHERE c.id = context_member.context_id AND c.household_id = app_household()));
GRANT SELECT, INSERT ON context_member TO money_app;

ALTER TABLE context_place ENABLE ROW LEVEL SECURITY;
CREATE POLICY context_place_household ON context_place USING (
  EXISTS (SELECT 1 FROM context c WHERE c.id = context_place.context_id AND c.household_id = app_household()));
GRANT SELECT, INSERT ON context_place TO money_app;

ALTER TABLE txn_context ENABLE ROW LEVEL SECURITY;
CREATE POLICY txn_context_visible ON txn_context USING (can_see_entry(entry_id));
GRANT SELECT, INSERT, UPDATE ON txn_context TO money_app;

ALTER TABLE obligation ENABLE ROW LEVEL SECURITY;
CREATE POLICY obligation_visible ON obligation USING (
  household_id = app_household() AND (member_id IS NULL OR member_id = app_member()));
GRANT SELECT ON obligation TO money_app;

ALTER TABLE obligation_match ENABLE ROW LEVEL SECURITY;
CREATE POLICY obligation_match_visible ON obligation_match USING (
  EXISTS (SELECT 1 FROM obligation o WHERE o.id = obligation_match.obligation_id
          AND o.household_id = app_household() AND (o.member_id IS NULL OR o.member_id = app_member())));
GRANT SELECT ON obligation_match TO money_app;

ALTER TABLE inbox_item ENABLE ROW LEVEL SECURITY;
CREATE POLICY inbox_item_visible ON inbox_item USING (
  household_id = app_household() AND (member_id = app_member() OR (member_id IS NULL AND app_is_admin())));
GRANT SELECT, UPDATE ON inbox_item TO money_app;

ALTER TABLE statement_import ENABLE ROW LEVEL SECURITY;
CREATE POLICY statement_import_visible ON statement_import USING (
  household_id = app_household() AND can_see_registry(registry_id));
GRANT SELECT, INSERT ON statement_import TO money_app;

-- System-only tables (no grants to money_app): job, books_check_run, sync_cursor, agent_log.
-- Global reference data stays readable.
GRANT SELECT ON instrument, corporate_action, tax_category, rule_def, rule_source, rule_version,
                gate_policy, parser_template TO money_app;

-- The baseline views read through row-level security as the caller.
ALTER VIEW v_spend_monthly SET (security_invoker = true);
ALTER VIEW v_splitwise_balances SET (security_invoker = true);
ALTER VIEW v_holdings SET (security_invoker = true);

COMMIT;
