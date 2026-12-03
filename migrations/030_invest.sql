-- 030_invest.sql: P5 investments. Trades from contract notes and CAS statements, FIFO lots per
-- holding pool, disposals with their cost, and the instrument facts the tax rules read.
--
-- Model:
--  * A holding pool is where FIFO runs: one demat account (contract notes) or one mutual-fund folio
--    (CAS). The law applies FIFO per demat account, and CAS statements apply it per folio.
--  * `trade` is the normalised record of every acquisition and transfer, from any source. It is
--    the input; `lot` and `disposal` are derived from it by replaying a pool's trades in order
--    (backend/invest), so a trade that arrives late (an earlier contract note imported after a
--    later one) re-orders FIFO deterministically. Journal entries stay append-only: a sale whose
--    FIFO cost changes is reversed and posted again.
--  * Ledger amounts are at cost in paise. Capital gains in the ledger are the realised gain
--    (proceeds less deductible sale charges less FIFO cost) with no tax classification; whether a
--    gain is short- or long-term, and its rate, is decided by the tax engine from approved rules.
--
-- Writes run on the system pool after the API has checked the requesting member may see the
-- registry account (or is the owner); members read their own rows through row-level security.

BEGIN;

-- ---------------------------------------------------------------------------
-- 1. Instrument facts
-- ---------------------------------------------------------------------------
-- `facts_source` says how the facts were learned. A tax run refuses to classify an instrument whose
-- facts are only a guess (an INF... unit whose fund type the ISIN does not encode) until the owner
-- confirms them.
ALTER TABLE instrument
  ADD COLUMN amfi_code     TEXT,
  ADD COLUMN facts_source  TEXT NOT NULL DEFAULT 'guess' CHECK (facts_source IN ('guess','statement','owner')),
  ADD COLUMN created_at    TIMESTAMPTZ NOT NULL DEFAULT now();

-- ---------------------------------------------------------------------------
-- 2. Source documents
-- ---------------------------------------------------------------------------
CREATE TABLE contract_note (
  id                     BIGSERIAL PRIMARY KEY,
  household_id           BIGINT NOT NULL REFERENCES household(id),
  owner_member_id        BIGINT NOT NULL REFERENCES member(id),
  registry_id            BIGINT NOT NULL REFERENCES account_registry(id),   -- the demat account
  raw_event_id           BIGINT NOT NULL REFERENCES raw_event(id),          -- the file
  broker                 TEXT NOT NULL,                                     -- slug
  client_code            TEXT NOT NULL DEFAULT '',
  contract_no            TEXT NOT NULL,
  trade_date             DATE NOT NULL,
  obligation_paise       BIGINT,                                            -- pay-in/pay-out as printed (+ receivable)
  net_paise              BIGINT NOT NULL,                                   -- net receivable (+) / payable (-) as booked
  entry_id               BIGINT REFERENCES journal_entry(id),
  imported_by_member_id  BIGINT REFERENCES member(id),
  imported_at            TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (household_id, broker, contract_no)
);

CREATE TABLE contract_note_charge (
  id                BIGSERIAL PRIMARY KEY,
  contract_note_id  BIGINT NOT NULL REFERENCES contract_note(id),
  kind              TEXT NOT NULL,          -- brokerage, stt, stampDuty, gstIgst, ..., other
  name              TEXT NOT NULL,          -- as printed
  paise             BIGINT NOT NULL,        -- + cost, - credit
  deductible        BOOLEAN NOT NULL        -- deductible from capital gains (everything but STT)
);

CREATE TABLE cas_import (
  id                     BIGSERIAL PRIMARY KEY,
  household_id           BIGINT NOT NULL REFERENCES household(id),
  owner_member_id        BIGINT NOT NULL REFERENCES member(id),
  raw_event_id           BIGINT NOT NULL REFERENCES raw_event(id),
  kind                   TEXT NOT NULL,
  period_from            DATE,
  period_to              DATE,
  rows_total             INT NOT NULL,
  rows_new               INT NOT NULL,
  imported_by_member_id  BIGINT REFERENCES member(id),
  imported_at            TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- ---------------------------------------------------------------------------
-- 3. Holding pools and trades
-- ---------------------------------------------------------------------------
CREATE TABLE holding_pool (
  id               BIGSERIAL PRIMARY KEY,
  household_id     BIGINT NOT NULL REFERENCES household(id),
  owner_member_id  BIGINT NOT NULL REFERENCES member(id),
  kind             TEXT NOT NULL CHECK (kind IN ('demat','folio')),
  pool_key         TEXT NOT NULL,                       -- 'registry:<id>' or 'folio:<amc>:<folio no>'
  label            TEXT NOT NULL,
  registry_id      BIGINT REFERENCES account_registry(id),
  account_id       BIGINT NOT NULL REFERENCES account(id),          -- holdings at cost
  clearing_account_id BIGINT NOT NULL REFERENCES account(id),       -- broker / AMC settlement
  UNIQUE (household_id, owner_member_id, pool_key)
);

CREATE TABLE trade (
  id               BIGSERIAL PRIMARY KEY,
  household_id     BIGINT NOT NULL REFERENCES household(id),
  owner_member_id  BIGINT NOT NULL REFERENCES member(id),
  pool_id          BIGINT NOT NULL REFERENCES holding_pool(id),
  instrument_id    BIGINT NOT NULL REFERENCES instrument(id),
  side             TEXT NOT NULL CHECK (side IN ('buy','sell')),
  trade_date       DATE NOT NULL,
  seq              INT NOT NULL DEFAULT 0,               -- order within the source document
  qty              NUMERIC(20,6) NOT NULL CHECK (qty > 0),
  gross_paise      BIGINT NOT NULL CHECK (gross_paise >= 0),   -- qty x rate, before charges
  deductible_paise BIGINT NOT NULL DEFAULT 0,            -- charges added to cost (buy) or deducted from proceeds (sell)
  other_paise      BIGINT NOT NULL DEFAULT 0,            -- charges not deductible (STT)
  source           TEXT NOT NULL CHECK (source IN ('contract_note','cas','manual')),
  contract_note_id BIGINT REFERENCES contract_note(id),
  cas_import_id    BIGINT REFERENCES cas_import(id),
  dedupe_key       TEXT NOT NULL,
  raw_event_id     BIGINT REFERENCES raw_event(id),
  created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (household_id, dedupe_key)
);
CREATE INDEX trade_pool_idx ON trade (pool_id, instrument_id, trade_date, seq, id);
CREATE TRIGGER trade_immutable BEFORE UPDATE OR DELETE ON trade
  FOR EACH ROW EXECUTE FUNCTION forbid_mutation();

-- Derived rows: rebuilt by the FIFO replay of a (pool, instrument).
ALTER TABLE lot
  ADD COLUMN pool_id   BIGINT REFERENCES holding_pool(id),
  ADD COLUMN trade_id  BIGINT REFERENCES trade(id);
CREATE UNIQUE INDEX lot_trade_idx ON lot (trade_id);
CREATE INDEX lot_pool_idx ON lot (pool_id, instrument_id, acquired_on, id);

ALTER TABLE disposal
  ADD COLUMN trade_id        BIGINT REFERENCES trade(id),
  ADD COLUMN cost_paise      BIGINT,           -- FIFO cost of qty from the lot (lot cost x qty / qty_original, largest remainder)
  ADD COLUMN acquired_on     DATE,             -- the lot's date, copied for the tax run
  ADD COLUMN speculative     BOOLEAN NOT NULL DEFAULT false;   -- intraday square-off: business income, not capital gains
CREATE INDEX disposal_trade_idx ON disposal (trade_id);

-- The journal entry each trade's sale currently stands on, so a changed FIFO cost reverses it.
CREATE TABLE sale_booking (
  trade_id     BIGINT PRIMARY KEY REFERENCES trade(id),
  household_id BIGINT NOT NULL REFERENCES household(id),
  entry_id     BIGINT NOT NULL REFERENCES journal_entry(id),
  cost_paise   BIGINT NOT NULL,
  gain_paise   BIGINT NOT NULL
);

-- ---------------------------------------------------------------------------
-- 4. Holdings checks: a statement's closing units per pool and instrument.
-- ---------------------------------------------------------------------------
CREATE TABLE holding_assertion (
  id             BIGSERIAL PRIMARY KEY,
  household_id   BIGINT NOT NULL REFERENCES household(id),
  pool_id        BIGINT NOT NULL REFERENCES holding_pool(id),
  instrument_id  BIGINT NOT NULL REFERENCES instrument(id),
  as_of          DATE NOT NULL,
  qty            NUMERIC(20,6) NOT NULL,
  opening        BOOLEAN NOT NULL DEFAULT false,   -- a statement's opening units, bought before any record here
  raw_event_id   BIGINT REFERENCES raw_event(id),
  UNIQUE (pool_id, instrument_id, as_of)
);

-- Inbox kinds for investments. Appended to whatever the constraint allows by now, so other
-- migrations' kinds are kept.
DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  -- The constraint is either the baseline's ARRAY['a'::text, ...] or 020's '{a,b}'::text[].
  IF def LIKE '%''{%' THEN
    kinds := string_to_array(substring(def FROM '''\{([^}]*)\}'''), ',');
  ELSE
    SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '''([a-z_]+)''', 'g') AS m;
  END IF;
  kinds := kinds || ARRAY['missing_acquisition','holdings_mismatch','cas_unhandled','instrument_facts'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE format('ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind = ANY (%L::text[]))', kinds);
END $$;

-- ---------------------------------------------------------------------------
-- 5. Row-level security: a member sees the investments they legally own.
-- ---------------------------------------------------------------------------
ALTER TABLE contract_note ENABLE ROW LEVEL SECURITY;
CREATE POLICY contract_note_owner ON contract_note USING (household_id = app_household() AND owner_member_id = app_member());
ALTER TABLE contract_note_charge ENABLE ROW LEVEL SECURITY;
CREATE POLICY contract_note_charge_owner ON contract_note_charge USING (
  EXISTS (SELECT 1 FROM contract_note c WHERE c.id = contract_note_charge.contract_note_id
          AND c.household_id = app_household() AND c.owner_member_id = app_member()));
ALTER TABLE cas_import ENABLE ROW LEVEL SECURITY;
CREATE POLICY cas_import_owner ON cas_import USING (household_id = app_household() AND owner_member_id = app_member());
ALTER TABLE holding_pool ENABLE ROW LEVEL SECURITY;
CREATE POLICY holding_pool_owner ON holding_pool USING (household_id = app_household() AND owner_member_id = app_member());
ALTER TABLE trade ENABLE ROW LEVEL SECURITY;
CREATE POLICY trade_owner ON trade USING (household_id = app_household() AND owner_member_id = app_member());
ALTER TABLE sale_booking ENABLE ROW LEVEL SECURITY;
CREATE POLICY sale_booking_owner ON sale_booking USING (
  EXISTS (SELECT 1 FROM trade t WHERE t.id = sale_booking.trade_id
          AND t.household_id = app_household() AND t.owner_member_id = app_member()));
ALTER TABLE holding_assertion ENABLE ROW LEVEL SECURITY;
CREATE POLICY holding_assertion_owner ON holding_assertion USING (
  EXISTS (SELECT 1 FROM holding_pool p WHERE p.id = holding_assertion.pool_id
          AND p.household_id = app_household() AND p.owner_member_id = app_member()));

GRANT SELECT ON contract_note, contract_note_charge, cas_import, holding_pool, trade, sale_booking,
                holding_assertion TO money_app;

-- Holdings per owner and pool, at FIFO cost.
DROP VIEW v_holdings;
CREATE VIEW v_holdings WITH (security_invoker = true) AS
SELECT l.household_id, l.owner_member_id, l.pool_id, i.id AS instrument_id, i.isin, i.symbol, i.name,
       SUM(l.qty_remaining) AS qty,
       SUM(ROUND(l.cost_paise * l.qty_remaining / l.qty_original))::BIGINT AS cost_paise
FROM lot l JOIN instrument i ON i.id = l.instrument_id
WHERE l.qty_remaining > 0
GROUP BY l.household_id, l.owner_member_id, l.pool_id, i.id, i.isin, i.symbol, i.name;
GRANT SELECT ON v_holdings TO money_app, agent_ro;

COMMIT;
