-- 090_allowances.sql: F1 allowances (pocket money) and money requests (backend/allow).
--
--  * allowance: a standing amount one member gives another every week or month, with an optional
--    spending budget for the period. Each period's instalment becomes a money_request of kind
--    'allowance', already approved, and the payer gets a card with a prefilled UPI link.
--  * money_request: a member asks for money ("₹2,000 for books"). The approver (a named member, or
--    any admin when null) approves with a prefilled UPI link, or declines with a note. The payer's
--    debit (or the requester's credit) of the same amount closes it; "paid in cash" closes it by hand.
--
-- No money moves here: a request is context, and the payment goes through the member's UPI app and
-- is read from the bank SMS like any other. Writes go through the owner role after the API's checks.

BEGIN;

CREATE TABLE allowance (
  id                   BIGSERIAL PRIMARY KEY,
  household_id         BIGINT NOT NULL REFERENCES household(id),
  member_id            BIGINT NOT NULL REFERENCES member(id),           -- who gets it
  payer_member_id      BIGINT NOT NULL REFERENCES member(id),           -- who pays it
  amount_paise         BIGINT NOT NULL CHECK (amount_paise > 0),
  period               TEXT NOT NULL CHECK (period IN ('weekly','monthly')),
  day                  SMALLINT NOT NULL,                               -- weekly: 1 Mon..7 Sun; monthly: 1..28
  budget_paise         BIGINT CHECK (budget_paise > 0),                  -- optional cap on the member's own spending per period
  note                 TEXT CHECK (note IS NULL OR length(note) <= 100),
  starts_on            DATE NOT NULL,
  status               TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','paused','ended')),
  created_by_member_id BIGINT NOT NULL REFERENCES member(id),
  created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (member_id <> payer_member_id),
  CHECK ((period = 'weekly' AND day BETWEEN 1 AND 7) OR (period = 'monthly' AND day BETWEEN 1 AND 28))
);
CREATE INDEX allowance_household_idx ON allowance (household_id) WHERE status = 'active';

CREATE TABLE money_request (
  id                   BIGSERIAL PRIMARY KEY,
  household_id         BIGINT NOT NULL REFERENCES household(id),
  kind                 TEXT NOT NULL CHECK (kind IN ('request','allowance')),
  requester_member_id  BIGINT NOT NULL REFERENCES member(id),           -- who gets the money
  approver_member_id   BIGINT REFERENCES member(id),                    -- null: any admin; allowance: the payer
  amount_paise         BIGINT NOT NULL CHECK (amount_paise > 0),
  purpose              TEXT NOT NULL CHECK (length(btrim(purpose)) BETWEEN 1 AND 100),
  allowance_id         BIGINT REFERENCES allowance(id),
  period_start         DATE,
  status               TEXT NOT NULL DEFAULT 'pending'
                       CHECK (status IN ('pending','approved','declined','paid','cancelled')),
  decided_by_member_id BIGINT REFERENCES member(id),
  decided_at           TIMESTAMPTZ,
  answer_note          TEXT CHECK (answer_note IS NULL OR length(answer_note) <= 300),
  paid_proposal_id     BIGINT UNIQUE REFERENCES txn_proposal(id),       -- the debit or credit that paid it
  paid_how             TEXT CHECK (paid_how IN ('upi','cash','other')),
  paid_at              TIMESTAMPTZ,
  created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
  CHECK (kind = 'request' OR (allowance_id IS NOT NULL AND period_start IS NOT NULL)),
  CHECK (approver_member_id IS DISTINCT FROM requester_member_id),
  UNIQUE (allowance_id, period_start)
);
CREATE INDEX money_request_open_idx ON money_request (household_id, status) WHERE status IN ('pending','approved');

ALTER TABLE allowance ENABLE ROW LEVEL SECURITY;
CREATE POLICY allowance_visible ON allowance FOR SELECT USING (household_id = app_household() AND (
  member_id = app_member() OR payer_member_id = app_member() OR app_is_admin()));
GRANT SELECT ON allowance TO money_app;

ALTER TABLE money_request ENABLE ROW LEVEL SECURITY;
CREATE POLICY money_request_visible ON money_request FOR SELECT USING (household_id = app_household() AND (
  requester_member_id = app_member() OR approver_member_id = app_member() OR app_is_admin()));
GRANT SELECT ON money_request TO money_app;

COMMIT;
