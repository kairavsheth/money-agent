-- schema.sql: Expense + tax agent (PostgreSQL 16)
-- Conventions: money is BIGINT paise, quantities NUMERIC(20,6), debit = positive posting,
-- credit = negative posting. History is append-only: corrections are new rows, never edits.

BEGIN;

CREATE EXTENSION IF NOT EXISTS btree_gist;

-- ---------------------------------------------------------------------------
-- 0. Shared helpers
-- ---------------------------------------------------------------------------
CREATE FUNCTION forbid_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION '% on % is not allowed: append a reversing/superseding row instead',
    TG_OP, TG_TABLE_NAME;
END $$;

-- ---------------------------------------------------------------------------
-- 1. Raw events: everything that enters the system, stored once, never edited
-- ---------------------------------------------------------------------------
CREATE TABLE raw_event (
  id             BIGSERIAL PRIMARY KEY,
  source         TEXT NOT NULL CHECK (source IN ('sms','gmail','splitwise','pdf','csv','manual')),
  source_ref     TEXT NOT NULL,              -- gmail message-id, sms hash, splitwise expense id, file sha256
  received_at    TIMESTAMPTZ NOT NULL,
  sender         TEXT,
  body_raw       TEXT,                       -- stays local, never sent to an LLM
  body_redacted  TEXT NOT NULL,              -- account/card numbers and OTPs stripped; the only text an LLM may see
  content_sha256 TEXT NOT NULL,
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (source, source_ref)
);
CREATE TRIGGER raw_event_immutable BEFORE UPDATE OR DELETE ON raw_event
  FOR EACH ROW EXECUTE FUNCTION forbid_mutation();

CREATE TABLE sync_cursor (
  source      TEXT PRIMARY KEY,              -- 'gmail', 'splitwise', ...
  cursor      TEXT NOT NULL,                 -- historyId, updated_after timestamp, ...
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ---------------------------------------------------------------------------
-- 2. Double-entry ledger
-- ---------------------------------------------------------------------------
CREATE TABLE account (
  id         BIGSERIAL PRIMARY KEY,
  name       TEXT NOT NULL UNIQUE,           -- 'Expenses:Food:Dining', 'Assets:Bank:HDFC', 'Assets:Splitwise:Priya'
  kind       TEXT NOT NULL CHECK (kind IN ('asset','liability','equity','income','expense')),
  parent_id  BIGINT REFERENCES account(id),
  currency   CHAR(3) NOT NULL DEFAULT 'INR',
  closed_on  DATE
);

CREATE TABLE journal_entry (
  id           BIGSERIAL PRIMARY KEY,
  entry_date   DATE NOT NULL,
  narration    TEXT NOT NULL,
  raw_event_id BIGINT REFERENCES raw_event(id),
  created_by   TEXT NOT NULL CHECK (created_by IN ('system','user','agent')),
  reverses_id  BIGINT REFERENCES journal_entry(id),
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX journal_entry_date_idx ON journal_entry (entry_date);
CREATE TRIGGER journal_entry_immutable BEFORE UPDATE OR DELETE ON journal_entry
  FOR EACH ROW EXECUTE FUNCTION forbid_mutation();

CREATE TABLE posting (
  id            BIGSERIAL PRIMARY KEY,
  entry_id      BIGINT NOT NULL REFERENCES journal_entry(id),
  account_id    BIGINT NOT NULL REFERENCES account(id),
  amount_paise  BIGINT NOT NULL CHECK (amount_paise <> 0),
  memo          TEXT
);
CREATE INDEX posting_entry_idx   ON posting (entry_id);
CREATE INDEX posting_account_idx ON posting (account_id);
CREATE TRIGGER posting_immutable BEFORE UPDATE OR DELETE ON posting
  FOR EACH ROW EXECUTE FUNCTION forbid_mutation();

-- every entry must sum to zero, checked at commit so multi-posting entries can be inserted row by row
CREATE FUNCTION check_entry_balanced() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE s BIGINT;
BEGIN
  SELECT COALESCE(SUM(amount_paise), 0) INTO s FROM posting WHERE entry_id = NEW.entry_id;
  IF s <> 0 THEN
    RAISE EXCEPTION 'journal entry % is unbalanced by % paise', NEW.entry_id, s;
  END IF;
  RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER posting_balanced AFTER INSERT ON posting
  DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION check_entry_balanced();

-- ---------------------------------------------------------------------------
-- 3. Parsing, proposals and the confidence gate (where autonomy is earned)
-- ---------------------------------------------------------------------------
CREATE TABLE parser_template (
  id             BIGSERIAL PRIMARY KEY,
  sender_pattern TEXT NOT NULL,
  doc_kind       TEXT NOT NULL CHECK (doc_kind IN
                   ('bank_txn','card_txn','upi','demat_alert','contract_note','allotment','cas','other')),
  spec           JSONB NOT NULL,             -- regexes + field map; LLM may draft, humans/tests promote
  origin         TEXT NOT NULL CHECK (origin IN ('human','llm')),
  status         TEXT NOT NULL DEFAULT 'candidate' CHECK (status IN ('candidate','active','retired')),
  confirmations  INT NOT NULL DEFAULT 0,     -- candidate -> active after N confirmed parses
  failures       INT NOT NULL DEFAULT 0,
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE txn_proposal (
  id                    BIGSERIAL PRIMARY KEY,
  raw_event_id          BIGINT NOT NULL REFERENCES raw_event(id),
  parser_id             BIGINT REFERENCES parser_template(id),   -- NULL means LLM fallback
  dedupe_key            TEXT NOT NULL UNIQUE,                    -- UTR/ref + amount + date
  occurred_on           DATE NOT NULL,
  amount_paise          BIGINT NOT NULL CHECK (amount_paise > 0),
  direction             TEXT NOT NULL CHECK (direction IN ('debit','credit')),
  counterparty          TEXT,
  merchant_key          TEXT,
  suggested_account_id  BIGINT REFERENCES account(id),
  confidence            NUMERIC(4,3) NOT NULL CHECK (confidence BETWEEN 0 AND 1),
  status                TEXT NOT NULL DEFAULT 'pending'
                        CHECK (status IN ('pending','auto_posted','confirmed','edited','rejected')),
  decided_by            TEXT,
  decided_at            TIMESTAMPTZ,
  entry_id              BIGINT REFERENCES journal_entry(id),
  created_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX txn_proposal_pending_idx ON txn_proposal (status) WHERE status = 'pending';

CREATE TABLE merchant_memory (
  merchant_key       TEXT PRIMARY KEY,
  account_id         BIGINT NOT NULL REFERENCES account(id),
  confirmations      INT NOT NULL DEFAULT 0,
  overrides          INT NOT NULL DEFAULT 0,   -- times you changed the category
  last_confirmed_at  TIMESTAMPTZ
);

-- thresholds live in data so autonomy can widen (or be pulled back) without a deploy
CREATE TABLE gate_policy (
  id                BIGSERIAL PRIMARY KEY,
  scope             TEXT NOT NULL CHECK (scope IN ('global','doc_kind','merchant')),
  scope_key         TEXT NOT NULL DEFAULT '',
  min_confidence    NUMERIC(4,3) NOT NULL,
  min_confirmations INT NOT NULL,
  max_amount_paise  BIGINT NOT NULL,
  enabled           BOOLEAN NOT NULL DEFAULT true,
  UNIQUE (scope, scope_key)
);
INSERT INTO gate_policy (scope, min_confidence, min_confirmations, max_amount_paise)
VALUES ('global', 0.970, 3, 500000);          -- conservative start: Rs 5,000 cap

-- ---------------------------------------------------------------------------
-- 4. Splitwise
-- ---------------------------------------------------------------------------
CREATE TABLE splitwise_person (
  id                 BIGSERIAL PRIMARY KEY,
  splitwise_user_id  BIGINT NOT NULL UNIQUE,
  name               TEXT NOT NULL,
  account_id         BIGINT NOT NULL REFERENCES account(id)   -- receivable (+) / payable (-) with this person
);

CREATE TABLE splitwise_link (
  id                    BIGSERIAL PRIMARY KEY,
  entry_id              BIGINT REFERENCES journal_entry(id),
  splitwise_expense_id  BIGINT NOT NULL UNIQUE,
  group_id              BIGINT,
  total_paise           BIGINT NOT NULL,
  my_share_paise        BIGINT NOT NULL,
  remote_updated_at     TIMESTAMPTZ NOT NULL,
  remote_deleted        BOOLEAN NOT NULL DEFAULT false,
  last_synced_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ---------------------------------------------------------------------------
-- 5. Investments: instruments, lots, corporate actions, disposals
-- ---------------------------------------------------------------------------
-- Facts about the instrument. They are inputs to the tax rules (cg.classify, cg.deemed_short_term);
-- the rules, not this table, decide the tax category, so a change in law needs no data migration.
CREATE TABLE instrument (
  id            BIGSERIAL PRIMARY KEY,
  isin          TEXT UNIQUE,
  symbol        TEXT,
  name          TEXT NOT NULL,
  asset_class   TEXT NOT NULL,                -- 'equity_share','equity_mf','gold_etf','silver_etf','gold_fof','debt_mf','reit','bond','sgb','physical_gold', ...
  listed        BOOLEAN NOT NULL,
  stt_paid      BOOLEAN NOT NULL DEFAULT true,
  equity_pct    NUMERIC(5,2),                 -- domestic equity share of a fund
  debt_pct      NUMERIC(5,2),                 -- debt + money market share of a fund
  underlying    TEXT,                         -- 'equity','debt','gold','silver','international','mixed'
  fmv_31jan2018_paise_per_unit BIGINT         -- for grandfathering of pre-2018 holdings
);

CREATE TABLE lot (
  id             BIGSERIAL PRIMARY KEY,
  instrument_id  BIGINT NOT NULL REFERENCES instrument(id),
  broker         TEXT,
  acquired_on    DATE NOT NULL,
  qty_original   NUMERIC(20,6) NOT NULL CHECK (qty_original > 0),
  qty_remaining  NUMERIC(20,6) NOT NULL CHECK (qty_remaining >= 0),
  cost_paise     BIGINT NOT NULL,                         -- total cost of the original quantity
  raw_event_id   BIGINT REFERENCES raw_event(id),
  entry_id       BIGINT REFERENCES journal_entry(id),
  CHECK (qty_remaining <= qty_original)
);
CREATE INDEX lot_fifo_idx ON lot (instrument_id, acquired_on, id) WHERE qty_remaining > 0;

CREATE TABLE corporate_action (
  id             BIGSERIAL PRIMARY KEY,
  instrument_id  BIGINT NOT NULL REFERENCES instrument(id),
  kind           TEXT NOT NULL CHECK (kind IN ('split','bonus','merger','demerger','rename')),
  ex_date        DATE NOT NULL,
  ratio_num      INT,
  ratio_den      INT,
  detail         JSONB,
  applied_at     TIMESTAMPTZ
);

CREATE TABLE disposal (
  id                       BIGSERIAL PRIMARY KEY,
  lot_id                   BIGINT NOT NULL REFERENCES lot(id),
  sold_on                  DATE NOT NULL,                 -- the date rules are looked up by, not the tax year
  qty                      NUMERIC(20,6) NOT NULL CHECK (qty > 0),
  proceeds_paise           BIGINT NOT NULL,
  transfer_expenses_paise  BIGINT NOT NULL DEFAULT 0,
  raw_event_id             BIGINT REFERENCES raw_event(id),
  entry_id                 BIGINT REFERENCES journal_entry(id)
);

-- ---------------------------------------------------------------------------
-- 6. Tax rules: effective-dated, append-only, every row cites its source
-- ---------------------------------------------------------------------------
-- rule_def is the vocabulary the engine understands. The LLM can only fill in values for keys
-- that exist here and must pass value_schema. A change it cannot express becomes a rule_change_proposal
-- with status 'unsupported' (a code ticket), never a forced fit.
CREATE TABLE rule_def (
  rule_key      TEXT PRIMARY KEY,                -- e.g. 'cg.listed_equity.ltcg_rate'
  tier          SMALLINT NOT NULL CHECK (tier IN (1, 2)),   -- 1 = parameter/table, 2 = JSONLogic predicate
  lookup        TEXT NOT NULL DEFAULT 'transaction_date'
                CHECK (lookup IN ('transaction_date','tax_year')),
                -- transaction_date: rule_at(key, sale/txn date). tax_year: rule_at(key, first day of the FY).
                -- Rates and holding periods change mid-year; exemptions, slabs, deductions and cess apply per year.
  description   TEXT NOT NULL,
  value_schema  JSONB NOT NULL                   -- JSON Schema, validated in the app before insert
);

CREATE TABLE rule_source (
  id          BIGSERIAL PRIMARY KEY,
  kind        TEXT NOT NULL CHECK (kind IN ('act','finance_act','notification','circular','budget_speech','manual')),
  title       TEXT NOT NULL,
  url         TEXT,
  doc_sha256  TEXT,
  raw_text    TEXT,
  fetched_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE rule_version (
  id             BIGSERIAL PRIMARY KEY,
  rule_key       TEXT NOT NULL REFERENCES rule_def(rule_key),
  value          JSONB NOT NULL,
  effective      DATERANGE NOT NULL,             -- when the LAW applies (transaction date), '[)' bounds
  status         TEXT NOT NULL DEFAULT 'draft' CHECK (status IN ('draft','approved','superseded','rejected')),
  source_id      BIGINT REFERENCES rule_source(id),
  source_ref     TEXT,                           -- section / clause in the source
  source_quote   TEXT,                           -- the exact passage the value was read from
  extracted_by   TEXT,                           -- model id or 'human'
  verified_by    TEXT,                           -- second, independent pass
  approved_by    TEXT,
  approved_at    TIMESTAMPTZ,
  supersedes_id  BIGINT REFERENCES rule_version(id),
  recorded_at    TIMESTAMPTZ NOT NULL DEFAULT now(),   -- when WE learned it (second time axis)
  CHECK (NOT isempty(effective) AND NOT lower_inf(effective)),
  CHECK (status <> 'approved' OR (approved_by IS NOT NULL AND approved_at IS NOT NULL
                                  AND source_id IS NOT NULL AND source_quote IS NOT NULL)),
  -- two approved versions of one rule can never apply on the same date
  EXCLUDE USING gist (rule_key WITH =, effective WITH &&) WHERE (status = 'approved')
);

CREATE FUNCTION rule_version_guard() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE activating BOOLEAN := COALESCE(current_setting('app.activating', true), 'off') = 'on';
BEGIN
  IF TG_OP = 'INSERT' THEN
    IF NEW.status IN ('approved','superseded') AND NOT activating THEN
      RAISE EXCEPTION 'rule_version rows become approved only through activate_rule_version()';
    END IF;
    RETURN NEW;
  END IF;
  IF TG_OP = 'DELETE' THEN
    IF OLD.status IN ('approved','superseded') THEN
      RAISE EXCEPTION 'rule_version % is part of history and cannot be deleted', OLD.id;
    END IF;
    RETURN OLD;
  END IF;
  -- UPDATE
  IF OLD.status = 'superseded' THEN
    RAISE EXCEPTION 'superseded rule_version % is frozen', OLD.id;
  END IF;
  IF OLD.status = 'approved' THEN
    IF NEW.status <> 'superseded' OR (to_jsonb(NEW) - 'status') <> (to_jsonb(OLD) - 'status') THEN
      RAISE EXCEPTION 'approved rule_version % is immutable; supersede it instead', OLD.id;
    END IF;
  ELSIF NEW.status = 'approved' AND NOT activating THEN
    RAISE EXCEPTION 'rule_version rows become approved only through activate_rule_version()';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER rule_version_guard_trg BEFORE INSERT OR UPDATE OR DELETE ON rule_version
  FOR EACH ROW EXECUTE FUNCTION rule_version_guard();

-- Approve a draft. Anything it overlaps is split around it: the old row is superseded and
-- its untouched date ranges are re-inserted as new approved rows, so history is never edited.
CREATE FUNCTION activate_rule_version(p_id BIGINT, p_approver TEXT) RETURNS VOID LANGUAGE plpgsql AS $$
DECLARE n rule_version%ROWTYPE; o rule_version%ROWTYPE;
BEGIN
  SELECT * INTO n FROM rule_version WHERE id = p_id AND status = 'draft' FOR UPDATE;
  IF NOT FOUND THEN RAISE EXCEPTION 'rule_version % is not a draft', p_id; END IF;
  IF n.source_id IS NULL OR n.source_quote IS NULL THEN
    RAISE EXCEPTION 'rule_version % has no source citation', p_id;
  END IF;
  PERFORM set_config('app.activating', 'on', true);
  FOR o IN SELECT * FROM rule_version
           WHERE rule_key = n.rule_key AND status = 'approved' AND effective && n.effective
           ORDER BY effective FOR UPDATE
  LOOP
    UPDATE rule_version SET status = 'superseded' WHERE id = o.id;
    IF lower(o.effective) < lower(n.effective) THEN
      INSERT INTO rule_version (rule_key, value, effective, status, source_id, source_ref, source_quote,
                                extracted_by, verified_by, approved_by, approved_at, supersedes_id)
      VALUES (o.rule_key, o.value, daterange(lower(o.effective), lower(n.effective), '[)'), 'approved',
              o.source_id, o.source_ref, o.source_quote, o.extracted_by, o.verified_by,
              o.approved_by, o.approved_at, o.id);
    END IF;
    IF NOT upper_inf(n.effective) AND (upper_inf(o.effective) OR upper(o.effective) > upper(n.effective)) THEN
      INSERT INTO rule_version (rule_key, value, effective, status, source_id, source_ref, source_quote,
                                extracted_by, verified_by, approved_by, approved_at, supersedes_id)
      VALUES (o.rule_key, o.value, daterange(upper(n.effective), upper(o.effective), '[)'), 'approved',
              o.source_id, o.source_ref, o.source_quote, o.extracted_by, o.verified_by,
              o.approved_by, o.approved_at, o.id);
    END IF;
  END LOOP;
  UPDATE rule_version SET status = 'approved', approved_by = p_approver, approved_at = now() WHERE id = n.id;
  PERFORM set_config('app.activating', 'off', true);
END $$;

-- The only way the engine reads a rule. No approved rule for that date is an error, never a default.
CREATE FUNCTION rule_version_at(p_key TEXT, p_on DATE) RETURNS rule_version LANGUAGE plpgsql STABLE AS $$
DECLARE r rule_version%ROWTYPE;
BEGIN
  SELECT * INTO r FROM rule_version
   WHERE rule_key = p_key AND status = 'approved' AND effective @> p_on;
  IF NOT FOUND THEN
    RAISE EXCEPTION 'no approved rule % effective on %', p_key, p_on;
  END IF;
  RETURN r;
END $$;

CREATE FUNCTION rule_at(p_key TEXT, p_on DATE) RETURNS JSONB LANGUAGE sql STABLE AS $$
  SELECT (rule_version_at(p_key, p_on)).value
$$;

-- Each LLM-assisted update is one proposal: extracted drafts + the evidence for approving them.
CREATE TABLE rule_change_proposal (
  id                 BIGSERIAL PRIMARY KEY,
  source_id          BIGINT NOT NULL REFERENCES rule_source(id),
  status             TEXT NOT NULL DEFAULT 'extracting'
                     CHECK (status IN ('extracting','needs_review','approved','rejected','unsupported')),
  draft_version_ids  BIGINT[] NOT NULL DEFAULT '{}',
  unsupported_notes  TEXT,                       -- changes the vocabulary/engine cannot express yet
  tests_passed       INT,
  tests_failed       INT,
  impact_preview     JSONB,                      -- your portfolio's tax before vs after, per FY
  extractor_run      JSONB,                      -- model, prompt hash
  verifier_run       JSONB,
  created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
  decided_by         TEXT,
  decided_at         TIMESTAMPTZ
);

-- Golden tests: official worked examples, LLM-generated cases, regressions and your own history.
CREATE TABLE rule_test (
  id           BIGSERIAL PRIMARY KEY,
  engine_fn    TEXT NOT NULL,                    -- which engine function this exercises
  name         TEXT NOT NULL,
  as_of        DATE NOT NULL,
  input        JSONB NOT NULL,
  expected     JSONB NOT NULL,
  origin       TEXT NOT NULL CHECK (origin IN ('official_example','llm_generated','regression','own_portfolio')),
  source_id    BIGINT REFERENCES rule_source(id),
  active       BOOLEAN NOT NULL DEFAULT true
);

-- Reproducible tax runs: same inputs + same rule versions must give the same output.
CREATE TABLE tax_run (
  id                BIGSERIAL PRIMARY KEY,
  tax_year          TEXT NOT NULL,               -- '2026-27'
  kind              TEXT NOT NULL CHECK (kind IN ('capital_gains','advance_tax','itr_summary')),
  ran_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  engine_version    TEXT NOT NULL,
  inputs_sha256     TEXT NOT NULL,
  rule_version_ids  BIGINT[] NOT NULL,
  output            JSONB NOT NULL,
  trace             JSONB NOT NULL               -- per figure: rule_version id, source_ref, working
);

-- ---------------------------------------------------------------------------
-- 7. Agent surface: read-only views, plus an audit log of everything it did
-- ---------------------------------------------------------------------------
CREATE TABLE agent_log (
  id       BIGSERIAL PRIMARY KEY,
  at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  actor    TEXT NOT NULL,
  tool     TEXT NOT NULL,
  args     JSONB,
  outcome  TEXT
);

CREATE VIEW v_spend_monthly AS
SELECT date_trunc('month', je.entry_date)::date AS month,
       a.name AS category,
       SUM(p.amount_paise) AS spend_paise
FROM posting p
JOIN journal_entry je ON je.id = p.entry_id
JOIN account a ON a.id = p.account_id
WHERE a.kind = 'expense'
GROUP BY 1, 2;

CREATE VIEW v_splitwise_balances AS       -- positive = they owe you
SELECT sp.name, SUM(p.amount_paise) AS balance_paise
FROM splitwise_person sp
JOIN posting p ON p.account_id = sp.account_id
GROUP BY sp.name;

CREATE VIEW v_holdings AS
SELECT i.symbol, i.name, SUM(l.qty_remaining) AS qty,
       SUM(ROUND(l.cost_paise * l.qty_remaining / l.qty_original))::BIGINT AS cost_paise
FROM lot l JOIN instrument i ON i.id = l.instrument_id
WHERE l.qty_remaining > 0
GROUP BY i.symbol, i.name;

DO $$ BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'agent_ro') THEN CREATE ROLE agent_ro NOLOGIN; END IF;
END $$;
GRANT SELECT ON v_spend_monthly, v_splitwise_balances, v_holdings TO agent_ro;

-- ---------------------------------------------------------------------------
-- 8. Tax vocabulary + DRAFT seed rules
-- ---------------------------------------------------------------------------
-- Categories follow the "nature of security" rows of the Income Tax Department's holding-period table.
-- Holding periods and rates differ by category, by listed/unlisted, and by transfer date, so each
-- category gets its own holding rule and rate rule. Adding a category is a migration plus tests (tier 3):
-- the engine and the cg.classify predicate must both learn it.
CREATE TABLE tax_category (
  code         TEXT PRIMARY KEY,
  description  TEXT NOT NULL
);
INSERT INTO tax_category (code, description) VALUES
 ('equity_share',              'Equity shares'),
 ('preference_share',          'Preference shares'),
 ('equity_oriented_fund_unit', 'Units of equity-oriented funds, including equity ETFs'),
 ('uti_unit',                  'Units of UTI'),
 ('business_trust_unit',       'REIT and InvIT units'),
 ('other_unit',                'Other units: gold and silver ETFs, gold and international fund-of-funds, non-equity MFs'),
 ('debenture',                 'Debentures'),
 ('government_security',       'Government securities'),
 ('zero_coupon_bond',          'Zero coupon bonds'),
 ('other_bond',                'Other bonds'),
 ('immovable_property',        'Land or building'),
 ('other_asset',               'Physical gold and silver, and any other capital asset');

INSERT INTO rule_def (rule_key, tier, description, value_schema)
SELECT 'cg.holding.' || code, 1,
       'Holding period in months; gains are long-term when held for MORE than this. Category: ' || description,
       '{"type":"object","required":["listed","unlisted"],"additionalProperties":false,"properties":{"listed":{"type":"integer","minimum":0},"unlisted":{"type":"integer","minimum":0}}}'::jsonb
FROM tax_category;

INSERT INTO rule_def (rule_key, tier, description, value_schema)
SELECT 'cg.rate.' || code, 1,
       'STCG and LTCG treatment (flat rate or slab, indexation, exemption eligibility). Category: ' || description,
       '{"type":"object","required":["listed"],"additionalProperties":false,"properties":{"listed":{"$ref":"#/$defs/regime"},"unlisted":{"$ref":"#/$defs/regime"}},"$defs":{"regime":{"type":"object","required":["stcg","ltcg"],"additionalProperties":false,"properties":{"stcg":{"$ref":"#/$defs/term"},"ltcg":{"$ref":"#/$defs/term"}}},"term":{"type":"object","required":["mode"],"additionalProperties":false,"properties":{"mode":{"enum":["flat","slab"]},"rate":{"type":"number","minimum":0,"maximum":1},"indexation":{"type":"boolean"},"exemption":{"type":"boolean"}}}}}'::jsonb
FROM tax_category;

INSERT INTO rule_def (rule_key, tier, description, value_schema) VALUES
 ('cg.classify', 2,
  'JSONLogic that returns a tax_category code. Variables: asset_class, listed, stt_paid, equity_pct, debt_pct, underlying, acquired_on, sold_on (ISO dates compare as strings).',
  '{"type":"object","required":["jsonlogic"],"additionalProperties":false,"properties":{"jsonlogic":{"type":"object"}}}'),
 ('cg.deemed_short_term', 2,
  'JSONLogic that returns true when gains are deemed short-term whatever the holding period (the specified-mutual-fund rule). Same variables as cg.classify.',
  '{"type":"object","required":["jsonlogic"],"additionalProperties":false,"properties":{"jsonlogic":{"type":"object"}}}'),
 ('cg.ltcg_exemption', 1, 'Annual LTCG exemption in paise (aggregate for the tax year), for categories whose rate rule sets exemption = true',
  '{"type":"object","required":["amount_paise"],"additionalProperties":false,"properties":{"amount_paise":{"type":"integer","minimum":0}}}'),
 ('cg.grandfathering_cutoff', 1, 'Cost-of-acquisition floor date for holdings bought before it',
  '{"type":"object","required":["date"],"additionalProperties":false,"properties":{"date":{"type":"string","format":"date"}}}'),
 ('tax.cess', 1, 'Health and education cess on tax plus surcharge',
  '{"type":"object","required":["rate"],"additionalProperties":false,"properties":{"rate":{"type":"number","minimum":0,"maximum":1}}}');

UPDATE rule_def SET lookup = 'tax_year' WHERE rule_key IN ('cg.ltcg_exemption', 'tax.cess');

-- Seeds are DRAFTS with no source_quote on purpose: they cannot be activated until the real text is attached.
-- Only listed equity and equity-oriented funds are seeded. Everything else (gold/silver ETFs, gold and
-- international fund-of-funds, debt funds, bonds, property, physical gold, the cg.classify and
-- cg.deemed_short_term predicates, slabs) must come through the update pipeline from primary sources.
INSERT INTO rule_source (kind, title) VALUES ('manual', 'Seed values: UNVERIFIED, replace via proposal pipeline');

INSERT INTO rule_version (rule_key, value, effective, extracted_by, source_id) VALUES
 ('cg.holding.equity_share',              '{"listed":12,"unlisted":24}', daterange('2018-04-01', NULL, '[)'), 'seed', 1),
 ('cg.holding.equity_oriented_fund_unit', '{"listed":12,"unlisted":12}', daterange('2018-04-01', NULL, '[)'), 'seed', 1),
 ('cg.rate.equity_share', '{"listed":{"stcg":{"mode":"flat","rate":0.15},"ltcg":{"mode":"flat","rate":0.10,"indexation":false,"exemption":true}}}',
    daterange('2018-04-01','2024-07-23','[)'), 'seed', 1),
 ('cg.rate.equity_share', '{"listed":{"stcg":{"mode":"flat","rate":0.20},"ltcg":{"mode":"flat","rate":0.125,"indexation":false,"exemption":true}}}',
    daterange('2024-07-23', NULL, '[)'), 'seed', 1),
 ('cg.rate.equity_oriented_fund_unit', '{"listed":{"stcg":{"mode":"flat","rate":0.15},"ltcg":{"mode":"flat","rate":0.10,"indexation":false,"exemption":true}}}',
    daterange('2018-04-01','2024-07-23','[)'), 'seed', 1),
 ('cg.rate.equity_oriented_fund_unit', '{"listed":{"stcg":{"mode":"flat","rate":0.20},"ltcg":{"mode":"flat","rate":0.125,"indexation":false,"exemption":true}}}',
    daterange('2024-07-23', NULL, '[)'), 'seed', 1),
 ('cg.ltcg_exemption', '{"amount_paise":10000000}', daterange('2018-04-01','2024-04-01','[)'), 'seed', 1),  -- FY 2018-19 .. 2023-24
 ('cg.ltcg_exemption', '{"amount_paise":12500000}', daterange('2024-04-01', NULL, '[)'),       'seed', 1),  -- FY 2024-25 onward, aggregate for the year
 ('cg.grandfathering_cutoff', '{"date":"2018-01-31"}', daterange('2018-04-01', NULL, '[)'), 'seed', 1),
 ('tax.cess', '{"rate":0.04}', daterange('2018-04-01', NULL, '[)'), 'seed', 1);

-- Regression tests that pin the 23 Jul 2024 split-year behaviour (tax before cess, single sale, no other gains that year).
-- FY 2024-25: the rate follows the sale date, the 1.25 lakh exemption applies to the whole year.
INSERT INTO rule_test (engine_fn, name, as_of, input, expected, origin) VALUES
 ('cg_ltcg_tax', 'Listed equity LTCG 5L sold 22 Jul 2024: 10% over 1.25L (FY exemption)', '2024-07-22',
  '{"category":"equity_share","listed":true,"gain_paise":50000000,"exemption_used_paise":0,"holding_months":18}',
  '{"ltcg_tax_paise":3750000}', 'regression'),
 ('cg_ltcg_tax', 'Listed equity LTCG 5L sold 23 Jul 2024: 12.5% over 1.25L', '2024-07-23',
  '{"category":"equity_share","listed":true,"gain_paise":50000000,"exemption_used_paise":0,"holding_months":18}',
  '{"ltcg_tax_paise":4687500}', 'regression');

COMMIT;
