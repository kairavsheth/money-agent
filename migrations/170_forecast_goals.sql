-- 170_forecast_goals.sql: N2 cash-flow forecast, sinking funds and goals (backend/plan).
--
-- The forecast itself is computed, never stored: balances, bills, card dues, subscriptions,
-- deadlines, staff pay, pocket money, mandates and income found from repeated credits. Only what a
-- member said about an item is kept (forecast_skip: "rent is already paid", "that's not my salary").
--
-- goal is one of:
--  * savings: something the member (or the whole family, shared) is saving towards by a date: a
--    trip, education, a wedding. Found from budgets that start later, or added by hand.
--  * sinking: an annual or irregular cost the household already pays (a yearly bill, an insurance
--    premium, a yearly subscription, a card's annual fee), saved for a month at a time. Found from
--    those sources; source_key ties it back so it moves on to the next due date once it is paid.
-- goal_contribution is money set aside towards a goal: an earmark the member records ("set aside
-- ₹6,000"), or a ledger transfer into the goal's own account. No money moves here and nothing is
-- posted to the ledger: these are context-lane rows.

BEGIN;

CREATE TABLE IF NOT EXISTS goal (
  id                BIGSERIAL PRIMARY KEY,
  household_id      BIGINT NOT NULL REFERENCES household(id),
  kind              TEXT NOT NULL CHECK (kind IN ('savings','sinking')),
  name              TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 80),
  target_paise      BIGINT NOT NULL CHECK (target_paise > 0),
  due_on            DATE,                                   -- by when; sinking: the cost's next due date
  owner_member_id   BIGINT NOT NULL REFERENCES member(id),   -- who it is for and who is asked about it
  shared            BOOLEAN NOT NULL DEFAULT false,         -- the whole household sees it and adds to it
  account_id        BIGINT REFERENCES account(id),          -- savings account set aside for it: money moved in counts
  recurrence        TEXT NOT NULL DEFAULT 'none' CHECK (recurrence IN ('none','monthly','quarterly','half_yearly','yearly')),
  cycle_start       DATE NOT NULL,                          -- contributions from this day count
  source            TEXT NOT NULL DEFAULT 'member' CHECK (source IN ('member','bill','deadline','subscription','card_fee','budget')),
  source_key        TEXT,                                   -- 'bill:12', 'deadline:4', 'subscription:7', 'card_fee:3', 'context:5'
  status            TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('suggested','active','reached','dismissed','closed')),
  created_by        TEXT NOT NULL DEFAULT 'member' CHECK (created_by IN ('member','system','agent')),
  created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS goal_source_idx ON goal (household_id, source_key) WHERE source_key IS NOT NULL;
CREATE INDEX IF NOT EXISTS goal_household_idx ON goal (household_id, status);

CREATE TABLE IF NOT EXISTS goal_contribution (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  goal_id       BIGINT NOT NULL REFERENCES goal(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  amount_paise  BIGINT NOT NULL CHECK (amount_paise <> 0),   -- negative: taken back out
  on_date       DATE NOT NULL,
  how           TEXT NOT NULL CHECK (how IN ('set_aside','transfer','taken_out')),
  entry_id      BIGINT REFERENCES journal_entry(id),
  note          TEXT CHECK (note IS NULL OR length(note) <= 200),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS goal_contribution_goal_idx ON goal_contribution (goal_id, on_date);
CREATE UNIQUE INDEX IF NOT EXISTS goal_contribution_entry_idx ON goal_contribution (goal_id, entry_id) WHERE entry_id IS NOT NULL;

-- What a member said about a forecast item. until NULL: always (not a regular item at all).
CREATE TABLE IF NOT EXISTS forecast_skip (
  household_id  BIGINT NOT NULL REFERENCES household(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  item_key      TEXT NOT NULL,                           -- 'bill:12@2026-12-10', 'income:vpa:acme@x'
  until         DATE,
  reason        TEXT NOT NULL DEFAULT '',
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (member_id, item_key)
);

-- A member sees their own goals and every shared one; contributions follow the goal. Writes run on
-- the owner role after the API checks the caller (backend/plan).
ALTER TABLE goal ENABLE ROW LEVEL SECURITY;
CREATE POLICY goal_visible ON goal FOR SELECT USING (household_id = app_household()
  AND (shared OR owner_member_id = app_member()));
GRANT SELECT ON goal TO money_app;

ALTER TABLE goal_contribution ENABLE ROW LEVEL SECURITY;
CREATE POLICY goal_contribution_visible ON goal_contribution FOR SELECT USING (household_id = app_household()
  AND EXISTS (SELECT 1 FROM goal g WHERE g.id = goal_contribution.goal_id));
GRANT SELECT ON goal_contribution TO money_app;

ALTER TABLE forecast_skip ENABLE ROW LEVEL SECURITY;
CREATE POLICY forecast_skip_own ON forecast_skip FOR SELECT USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT ON forecast_skip TO money_app;

-- Inbox kinds:
--  * forecast_short: the member's accounts may run short in the next few weeks.
--  * goal_found: a yearly cost or a budget that starts later: "set aside ₹X a month for it?"
--  * goal_checkin: this month's set-aside for a goal or fund is still to do.
--  * goal_reached: a goal reached its target.
DO $$
DECLARE
  def TEXT;
  kinds TEXT[];
BEGIN
  SELECT pg_get_constraintdef(oid) INTO def FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%';
  SELECT array_agg(DISTINCT m[1]) INTO kinds FROM regexp_matches(def, '([a-z_]+)', 'g') AS m
    WHERE m[1] NOT IN ('kind', 'any', 'array', 'text', 'check', 'in');
  kinds := kinds || ARRAY['forecast_short', 'goal_found', 'goal_checkin', 'goal_reached'];
  SELECT array_agg(DISTINCT k ORDER BY k) INTO kinds FROM unnest(kinds) AS k;
  EXECUTE (SELECT 'ALTER TABLE inbox_item DROP CONSTRAINT ' || quote_ident(conname) FROM pg_constraint
    WHERE conrelid = 'inbox_item'::regclass AND contype = 'c' AND pg_get_constraintdef(oid) LIKE '%kind%');
  EXECUTE 'ALTER TABLE inbox_item ADD CONSTRAINT inbox_item_kind_check CHECK (kind IN ('
    || (SELECT string_agg(quote_literal(k), ',') FROM unnest(kinds) AS k) || '))';
END $$;

COMMIT;
