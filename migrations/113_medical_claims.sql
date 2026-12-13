-- 113_medical_claims.sql: medical bills and health-insurance claims (package L1).
--
-- Package classify (the one pass over raw_event) reads each new SMS, notification and email once in
-- code for health-insurance claim messages from insurers and TPAs: a claim registered or intimated,
-- a query for documents, approved, settled, rejected, and cashless pre-authorisations. Messages with
-- the same claim number are one medical_claim. A reimbursement claim that is filed or approved opens
-- a 'reimbursement' obligation (the money owed by the insurer), which the bank credit closes through
-- the obligation matcher. Once a day, larger payments filed under Expenses:Health:Medical at a
-- hospital, clinic or lab are asked about ("Claim it from insurance?") when the household has health
-- cover (status asked); the answer makes a claim to file, a cashless one, or one not claimed (dropped).
--
-- Open to every member of the household, with no gated access (owner, 2026-12-07): the family sees
-- each other's claims. Amounts here are context; nothing in this table posts to the ledger.

BEGIN;

CREATE TABLE medical_claim (
  id              BIGSERIAL PRIMARY KEY,
  household_id    BIGINT NOT NULL REFERENCES household(id),
  member_id       BIGINT REFERENCES member(id),            -- whose mail or phone it reached, or who added it; asked about it
  claim_ref       TEXT NOT NULL,                           -- the claim number (upper case, letters and digits), or 'pay:<entry id>'
  insurer         TEXT NOT NULL DEFAULT '',                -- insurer or TPA as read ("Star Health", "Medi Assist")
  patient         TEXT NOT NULL DEFAULT '',
  hospital        TEXT NOT NULL DEFAULT '',
  kind            TEXT NOT NULL DEFAULT 'unknown' CHECK (kind IN ('reimbursement','cashless','unknown')),
  status          TEXT NOT NULL CHECK (status IN ('asked','to_file','filed','query','approved','settled','rejected','dropped')),
  treated_on      DATE,                                    -- the payment's date, or when it was first heard of
  status_on       DATE,
  bill_paise      BIGINT CHECK (bill_paise > 0),           -- what was paid at the hospital (the payment)
  claimed_paise   BIGINT CHECK (claimed_paise > 0),
  approved_paise  BIGINT CHECK (approved_paise >= 0),
  settled_paise   BIGINT CHECK (settled_paise >= 0),
  entry_id        BIGINT REFERENCES journal_entry(id),     -- the hospital payment
  obligation_id   BIGINT REFERENCES obligation(id),        -- the reimbursement expected
  last_raw_event_id BIGINT REFERENCES raw_event(id),
  notes           TEXT NOT NULL DEFAULT '',
  created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (household_id, claim_ref)
);
CREATE INDEX medical_claim_entry_idx ON medical_claim (entry_id) WHERE entry_id IS NOT NULL;

-- Every message read, and the claim it moved (idempotent reading; the claim's history).
CREATE TABLE medical_claim_event (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  claim_id      BIGINT NOT NULL REFERENCES medical_claim(id),
  raw_event_id  BIGINT REFERENCES raw_event(id),
  event         TEXT NOT NULL CHECK (event IN ('filed','query','approved','settled','rejected','cashless','member')),
  amount_paise  BIGINT CHECK (amount_paise >= 0),
  on_date       DATE NOT NULL,
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  UNIQUE (claim_id, raw_event_id)
);

-- When hospital payments were last looked at (once a day).
CREATE TABLE medical_scan (
  household_id       BIGINT PRIMARY KEY REFERENCES household(id),
  pay_scanned_on     DATE,
  updated_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE medical_claim ENABLE ROW LEVEL SECURITY;
CREATE POLICY medical_claim_household ON medical_claim FOR SELECT USING (household_id = app_household());
GRANT SELECT ON medical_claim TO money_app;
ALTER TABLE medical_claim_event ENABLE ROW LEVEL SECURITY;
CREATE POLICY medical_claim_event_household ON medical_claim_event FOR SELECT USING (household_id = app_household());
GRANT SELECT ON medical_claim_event TO money_app;

COMMIT;
