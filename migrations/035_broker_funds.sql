-- 035_broker_funds.sql: brokers keep a running balance of the client's money (the funds account,
-- settled to the bank monthly or quarterly), so a contract note's net no longer has to meet a bank
-- entry. Each broker and client code gets a funds account (a 'wallet' in the registry); notes post
-- to it, bank pay-ins and payouts are transfers into and out of it, payout emails are matched to the
-- bank credits, and the broker's funds statements are checked against its balance. Mutual funds
-- settle with the bank directly: each CAS purchase, redemption or dividend payout is matched to its
-- bank entry. Replaces 034's daily note-to-bank matching.

BEGIN;

DROP TABLE settlement_match;
UPDATE inbox_item SET status = 'resolved', resolved_at = now()
  WHERE kind IN ('settlement_unmatched','broker_txn_unmatched') AND status = 'open';

-- A broker's funds account for one client code: the registry wallet and the demat it serves.
CREATE TABLE broker_funds (
  registry_id        BIGINT PRIMARY KEY REFERENCES account_registry(id),   -- kind 'wallet'
  household_id       BIGINT NOT NULL REFERENCES household(id),
  owner_member_id    BIGINT NOT NULL REFERENCES member(id),
  demat_registry_id  BIGINT NOT NULL UNIQUE REFERENCES account_registry(id),
  broker             TEXT NOT NULL,      -- slug
  client_code        TEXT NOT NULL,
  created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (household_id, broker, client_code)
);

-- A payout email: the broker says it sent funds to a bank account.
CREATE TABLE broker_payout (
  id                 BIGSERIAL PRIMARY KEY,
  household_id       BIGINT NOT NULL REFERENCES household(id),
  member_id          BIGINT NOT NULL REFERENCES member(id),         -- who received the email
  raw_event_id       BIGINT NOT NULL UNIQUE REFERENCES raw_event(id),
  funds_registry_id  BIGINT REFERENCES broker_funds(registry_id),   -- when the email names one
  broker             TEXT NOT NULL,
  client_code        TEXT NOT NULL DEFAULT '',
  amount_paise       BIGINT NOT NULL CHECK (amount_paise > 0),
  paid_on            DATE NOT NULL,
  bank_last4         TEXT,
  read_by            TEXT NOT NULL CHECK (read_by IN ('template','model')),
  created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- A bank entry booked as a transfer with a funds account (amount: + into the bank, - out of it).
CREATE TABLE broker_transfer (
  entry_id           BIGINT PRIMARY KEY REFERENCES journal_entry(id),
  household_id       BIGINT NOT NULL REFERENCES household(id),
  owner_member_id    BIGINT NOT NULL REFERENCES member(id),
  funds_registry_id  BIGINT NOT NULL REFERENCES broker_funds(registry_id),
  bank_registry_id   BIGINT NOT NULL REFERENCES account_registry(id),
  amount_paise       BIGINT NOT NULL CHECK (amount_paise <> 0),
  reclass_entry_id   BIGINT REFERENCES journal_entry(id),   -- nil when a phone proposal was placed directly
  payout_id          BIGINT UNIQUE REFERENCES broker_payout(id),
  matched_by         TEXT NOT NULL CHECK (matched_by IN ('name','payout','member')),
  created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- What a broker's funds statement says the balance was, and what our funds account said.
CREATE TABLE funds_statement (
  id                 BIGSERIAL PRIMARY KEY,
  household_id       BIGINT NOT NULL REFERENCES household(id),
  funds_registry_id  BIGINT NOT NULL REFERENCES broker_funds(registry_id),
  raw_event_id       BIGINT NOT NULL REFERENCES raw_event(id),
  as_of              DATE NOT NULL,
  closing_paise      BIGINT NOT NULL,       -- + broker holds our money
  created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (funds_registry_id, as_of)
);

-- A mutual-fund purchase, redemption or dividend payout from a CAS, and the bank entry that paid or
-- received it (amount: + into the bank, - out of it).
CREATE TABLE fund_settlement (
  id                 BIGSERIAL PRIMARY KEY,
  household_id       BIGINT NOT NULL REFERENCES household(id),
  owner_member_id    BIGINT NOT NULL REFERENCES member(id),
  pool_id            BIGINT NOT NULL REFERENCES holding_pool(id),
  entry_id           BIGINT NOT NULL UNIQUE REFERENCES journal_entry(id),   -- the CAS line's entry
  kind               TEXT NOT NULL CHECK (kind IN ('purchase','redemption','dividend')),
  trade_date         DATE NOT NULL,
  amount_paise       BIGINT NOT NULL CHECK (amount_paise <> 0),
  bank_entry_id      BIGINT UNIQUE REFERENCES journal_entry(id),
  reclass_entry_id   BIGINT REFERENCES journal_entry(id),
  matched_at         TIMESTAMPTZ
);
CREATE INDEX fund_settlement_open_idx ON fund_settlement (household_id, trade_date) WHERE bank_entry_id IS NULL;

-- Bank entries that are investment settlements: neither spending nor income, so every place that
-- leaves household transfers out leaves these out too.
CREATE VIEW investment_settlement WITH (security_invoker = true) AS
  SELECT entry_id FROM broker_transfer
  UNION ALL
  SELECT bank_entry_id FROM fund_settlement WHERE bank_entry_id IS NOT NULL;

-- Emails the payout reader has looked at (each is read once).
CREATE TABLE broker_email_check (
  raw_event_id  BIGINT PRIMARY KEY REFERENCES raw_event(id),
  household_id  BIGINT NOT NULL REFERENCES household(id),
  outcome       TEXT NOT NULL,    -- payout, not_payout, unreadable, model_failed
  checked_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE broker_funds ENABLE ROW LEVEL SECURITY;
CREATE POLICY broker_funds_read ON broker_funds USING (household_id = app_household() AND can_see_registry(registry_id));
ALTER TABLE broker_payout ENABLE ROW LEVEL SECURITY;
CREATE POLICY broker_payout_member ON broker_payout USING (household_id = app_household() AND member_id = app_member());
ALTER TABLE broker_transfer ENABLE ROW LEVEL SECURITY;
CREATE POLICY broker_transfer_owner ON broker_transfer USING (household_id = app_household() AND owner_member_id = app_member());
ALTER TABLE funds_statement ENABLE ROW LEVEL SECURITY;
CREATE POLICY funds_statement_owner ON funds_statement USING (
  EXISTS (SELECT 1 FROM broker_funds f WHERE f.registry_id = funds_statement.funds_registry_id
          AND f.household_id = app_household() AND f.owner_member_id = app_member()));
ALTER TABLE fund_settlement ENABLE ROW LEVEL SECURITY;
CREATE POLICY fund_settlement_owner ON fund_settlement USING (household_id = app_household() AND owner_member_id = app_member());
ALTER TABLE broker_email_check ENABLE ROW LEVEL SECURITY;
GRANT SELECT ON broker_funds, broker_payout, broker_transfer, funds_statement, fund_settlement, investment_settlement TO money_app;

-- Copied from 032: reads both forms the kind constraint is stored in ('{a,b}'::text[] after 020,
-- and the quoted list), so the existing kinds are kept.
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
  kinds := kinds || ARRAY['payout_unmatched','funds_mismatch','mf_settlement_unmatched'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ', ') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
