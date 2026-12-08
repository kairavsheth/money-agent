-- 180_sip_dividend_ipo_ais.sql: SIPs, dividends, IPO money and the AIS cross-check (package N3).
--
-- Everything here is found from the household's sources (SMS, mail, statements, CAS); nobody types
-- it in. Package invtrack reads each new message once (invtrack_scan is its cursor) in code, never a
-- model, and looks at bank lines once a day:
--
--  * sip: a running SIP (scheme, amount, day of the month, folio) from the fund house's or
--    registrar's mail and SMS, from SIP purchases in a CAS, or from the same monthly debit to a fund
--    platform. sip_instalment: each month's instalment, paid (a confirmation, a CAS line or the
--    bank debit), failed (the fund house said so) or missed (nothing a few days after the date).
--  * dividend: a dividend the household is owed or got: the registrar's or company's notice
--    (gross, TDS, net, record and payment dates) and the bank credit. A credit is booked to
--    Income:Dividends:<owner> (TDS to Assets:Tax-Credits:<owner>:TDS) only when two sources agree
--    or the member says so on a card; otherwise it stays a question.
--  * ipo_application: an IPO bid with its ASBA / UPI block, the allotment (shares, amount), the
--    debit for the allotted shares and the release of what was blocked. Money still blocked after a
--    non-allotment is a card. The debit for allotted shares is an investment, never spending
--    (ipo_settlement, part of investment_settlement).
--  * ais_import / ais_line / ais_check: the member's Annual Information Statement (the PDF from the
--    tax portal, by email or upload), its lines, and each line checked against the books per FY:
--    dividends per company, interest per bank, sales of securities, TDS. A mismatch is a card; the
--    member says which side is right. The AIS never writes the ledger.
--
-- Investment rows are private to the member they belong to (row-level security).

BEGIN;

CREATE TABLE IF NOT EXISTS invtrack_scan (
  household_id       BIGINT PRIMARY KEY REFERENCES household(id),
  last_raw_event_id  BIGINT NOT NULL DEFAULT 0,
  updated_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE invtrack_scan ENABLE ROW LEVEL SECURITY;

CREATE TABLE IF NOT EXISTS sip (
  id              BIGSERIAL PRIMARY KEY,
  household_id    BIGINT NOT NULL REFERENCES household(id),
  member_id       BIGINT NOT NULL REFERENCES member(id),
  scheme          TEXT NOT NULL DEFAULT '' CHECK (length(scheme) <= 200),
  fund_house      TEXT NOT NULL DEFAULT '' CHECK (length(fund_house) <= 100),
  folio_ref       TEXT NOT NULL DEFAULT '',            -- last 4 of the folio, when a source names it
  amount_paise    BIGINT CHECK (amount_paise IS NULL OR amount_paise > 0),
  day_of_month    INT CHECK (day_of_month BETWEEN 1 AND 31),
  status          TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','stopped')),
  source          TEXT NOT NULL CHECK (source IN ('message','cas','payments')),
  first_seen_on   DATE NOT NULL,
  last_paid_on    DATE,
  next_due_on     DATE,
  stopped_on      DATE,
  raw_event_id    BIGINT REFERENCES raw_event(id),
  dedupe_key      TEXT NOT NULL,
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (household_id, dedupe_key)
);

CREATE TABLE IF NOT EXISTS sip_instalment (
  id             BIGSERIAL PRIMARY KEY,
  sip_id         BIGINT NOT NULL REFERENCES sip(id),
  household_id   BIGINT NOT NULL REFERENCES household(id),
  member_id      BIGINT NOT NULL REFERENCES member(id),
  due_on         DATE NOT NULL,                        -- the month's SIP date
  status         TEXT NOT NULL CHECK (status IN ('paid','failed','missed')),
  amount_paise   BIGINT CHECK (amount_paise IS NULL OR amount_paise > 0),
  entry_id       BIGINT REFERENCES journal_entry(id),
  raw_event_id   BIGINT REFERENCES raw_event(id),
  reason         TEXT,
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (sip_id, due_on)
);

CREATE TABLE IF NOT EXISTS dividend (
  id               BIGSERIAL PRIMARY KEY,
  household_id     BIGINT NOT NULL REFERENCES household(id),
  member_id        BIGINT NOT NULL REFERENCES member(id),
  company          TEXT NOT NULL CHECK (length(company) <= 200),
  company_key      TEXT NOT NULL,
  record_date      DATE,
  pay_date         DATE,
  per_share        NUMERIC(18,4) CHECK (per_share IS NULL OR per_share > 0),   -- rupees per share, as announced
  shares           NUMERIC(20,4),
  gross_paise      BIGINT CHECK (gross_paise IS NULL OR gross_paise > 0),
  tds_paise        BIGINT CHECK (tds_paise IS NULL OR tds_paise >= 0),
  net_paise        BIGINT CHECK (net_paise IS NULL OR net_paise > 0),
  status           TEXT NOT NULL CHECK (status IN ('expected','asked','received','missing','not_ours')),
  entry_id         BIGINT UNIQUE REFERENCES journal_entry(id),   -- the bank credit
  proposal_id      BIGINT REFERENCES txn_proposal(id),           -- the phone's proposal for it, when not posted yet
  booked_entry_id  BIGINT REFERENCES journal_entry(id),          -- the entry that moved the credit to dividend income
  tds_entry_id     BIGINT REFERENCES journal_entry(id),          -- gross-up: TDS credit against dividend income
  raw_event_id     BIGINT REFERENCES raw_event(id),
  source           TEXT NOT NULL CHECK (source IN ('message','bank')),
  dedupe_key       TEXT NOT NULL,
  created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  decided_at       TIMESTAMPTZ,
  UNIQUE (household_id, dedupe_key)
);
CREATE INDEX IF NOT EXISTS dividend_open_idx ON dividend (household_id, member_id) WHERE status IN ('expected','asked');

CREATE TABLE IF NOT EXISTS ipo_application (
  id                    BIGSERIAL PRIMARY KEY,
  household_id          BIGINT NOT NULL REFERENCES household(id),
  member_id             BIGINT NOT NULL REFERENCES member(id),
  company               TEXT NOT NULL CHECK (length(company) <= 200),
  company_key           TEXT NOT NULL,
  account_ref           TEXT NOT NULL DEFAULT '',          -- last 4 of the bank account blocked
  applied_on            DATE NOT NULL,
  blocked_paise         BIGINT CHECK (blocked_paise IS NULL OR blocked_paise > 0),
  status                TEXT NOT NULL DEFAULT 'applied'
                        CHECK (status IN ('applied','allotted','not_allotted','released','withdrawn')),
  shares_allotted       INT CHECK (shares_allotted IS NULL OR shares_allotted >= 0),
  allotted_paise        BIGINT CHECK (allotted_paise IS NULL OR allotted_paise > 0),
  allotted_on           DATE,
  debited_paise         BIGINT,
  debit_entry_id        BIGINT REFERENCES journal_entry(id),
  released_on           DATE,
  last_raw_event_id     BIGINT REFERENCES raw_event(id),
  created_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (household_id, member_id, company_key)
);

-- Bank debits paid for allotted IPO shares: investments, not spending. Household-visible ids only
-- (the company stays private in ipo_application), so every member's views leave them out.
CREATE TABLE IF NOT EXISTS ipo_settlement (
  entry_id      BIGINT PRIMARY KEY REFERENCES journal_entry(id),
  household_id  BIGINT NOT NULL REFERENCES household(id)
);

CREATE TABLE IF NOT EXISTS ais_import (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  fy            TEXT NOT NULL CHECK (fy ~ '^\d{4}-\d{2}$'),
  sha256        TEXT NOT NULL,
  raw_event_id  BIGINT REFERENCES raw_event(id),
  lines         INT NOT NULL DEFAULT 0,
  warnings      TEXT[] NOT NULL DEFAULT '{}',
  imported_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (household_id, member_id, sha256)
);

CREATE TABLE IF NOT EXISTS ais_line (
  id            BIGSERIAL PRIMARY KEY,
  import_id     BIGINT NOT NULL REFERENCES ais_import(id),
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  fy            TEXT NOT NULL,
  code          TEXT NOT NULL,                 -- SFT-015, TDS-194A, ...
  category      TEXT NOT NULL,                 -- dividend, interest_savings, interest_deposit, securities_sale, ...
  description   TEXT NOT NULL DEFAULT '',
  source_name   TEXT NOT NULL DEFAULT '',
  source_id     TEXT NOT NULL DEFAULT '',      -- TAN or PAN of who reported it
  amount_paise  BIGINT NOT NULL,
  tds_paise     BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS ais_line_member_idx ON ais_line (household_id, member_id, fy);

CREATE TABLE IF NOT EXISTS ais_check (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  fy            TEXT NOT NULL,
  category      TEXT NOT NULL,
  source_key    TEXT NOT NULL,                 -- normalised payer ('' for a category total)
  source_name   TEXT NOT NULL DEFAULT '',
  ais_paise     BIGINT NOT NULL,
  ours_paise    BIGINT NOT NULL,
  status        TEXT NOT NULL CHECK (status IN ('match','mismatch','ais_right','ours_right')),
  checked_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  decided_at    TIMESTAMPTZ,
  UNIQUE (household_id, member_id, fy, category, source_key)
);

ALTER TABLE sip ENABLE ROW LEVEL SECURITY;
ALTER TABLE sip_instalment ENABLE ROW LEVEL SECURITY;
ALTER TABLE dividend ENABLE ROW LEVEL SECURITY;
ALTER TABLE ipo_application ENABLE ROW LEVEL SECURITY;
ALTER TABLE ipo_settlement ENABLE ROW LEVEL SECURITY;
ALTER TABLE ais_import ENABLE ROW LEVEL SECURITY;
ALTER TABLE ais_line ENABLE ROW LEVEL SECURITY;
ALTER TABLE ais_check ENABLE ROW LEVEL SECURITY;
CREATE POLICY sip_own ON sip FOR SELECT USING (household_id = app_household() AND member_id = app_member());
CREATE POLICY sip_instalment_own ON sip_instalment FOR SELECT USING (household_id = app_household() AND member_id = app_member());
CREATE POLICY dividend_own ON dividend FOR SELECT USING (household_id = app_household() AND member_id = app_member());
CREATE POLICY ipo_application_own ON ipo_application FOR SELECT USING (household_id = app_household() AND member_id = app_member());
CREATE POLICY ipo_settlement_read ON ipo_settlement FOR SELECT USING (household_id = app_household());
CREATE POLICY ais_import_own ON ais_import FOR SELECT USING (household_id = app_household() AND member_id = app_member());
CREATE POLICY ais_line_own ON ais_line FOR SELECT USING (household_id = app_household() AND member_id = app_member());
CREATE POLICY ais_check_own ON ais_check FOR SELECT USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT ON sip, sip_instalment, dividend, ipo_application, ipo_settlement, ais_import, ais_line, ais_check TO money_app;

-- IPO debits join the entries that are investment settlements (neither spending nor income).
CREATE OR REPLACE VIEW investment_settlement WITH (security_invoker = true) AS
  SELECT entry_id FROM broker_transfer
  UNION ALL
  SELECT bank_entry_id FROM fund_settlement WHERE bank_entry_id IS NOT NULL
  UNION ALL
  SELECT entry_id FROM ipo_settlement;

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
  kinds := kinds || ARRAY['sip_missed','dividend_check','dividend_missing','ipo_blocked','ais_mismatch'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ',') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
