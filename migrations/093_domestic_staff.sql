-- 093_domestic_staff.sql: domestic staff (package F2): cook, driver, help and the rest.
--
--  * staff: one person who works for the household, who pays them (employer_member_id), the
--    monthly salary, the usual pay day, how they are paid (cash or UPI) and the payment keys their
--    UPI/bank payments arrive under (txn_proposal.merchant_key). A person found from payments
--    (the same payee about the same amount every month) starts as 'suggested' until a member says
--    what they do; 'dismissed' means "not staff" and is never asked again.
--  * staff_event: salary, advance, advance recovered from a salary, festival bonus, leave, other.
--    Money events point at the proposal that paid them (cash ones are ordinary proposals from the
--    payer's float or wallet, so they go through the gate like any spend). A bonus can be owed
--    (added to the next salary). 'unsorted' is a payment to a staff member nobody has named yet.
--
-- Visible to the whole household (pay for the household's staff is a household cost). Written
-- on the owner role only.

BEGIN;

CREATE TABLE IF NOT EXISTS staff (
  id                   BIGSERIAL PRIMARY KEY,
  household_id         BIGINT NOT NULL REFERENCES household(id),
  name                 TEXT NOT NULL CHECK (length(name) BETWEEN 1 AND 80),
  role                 TEXT NOT NULL DEFAULT 'help'
                       CHECK (role IN ('cook','driver','help','cleaner','nanny','gardener','guard','other')),
  employer_member_id   BIGINT REFERENCES member(id),
  salary_paise         BIGINT CHECK (salary_paise IS NULL OR salary_paise > 0),
  pay_day              SMALLINT CHECK (pay_day BETWEEN 1 AND 31),
  pay_mode             TEXT NOT NULL DEFAULT 'cash' CHECK (pay_mode IN ('cash','upi','bank')),
  vpa                  TEXT CHECK (vpa IS NULL OR length(vpa) <= 100),
  merchant_keys        TEXT[] NOT NULL DEFAULT '{}',
  paid_leave_days      NUMERIC(4,1) NOT NULL DEFAULT 4 CHECK (paid_leave_days >= 0),
  deduct_leave         BOOLEAN NOT NULL DEFAULT false,   -- cut a day's pay for each day beyond paid_leave_days
  recover_paise_month  BIGINT CHECK (recover_paise_month IS NULL OR recover_paise_month > 0), -- NULL: all at the next salary
  status               TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('suggested','active','left','dismissed')),
  found_from           TEXT NOT NULL DEFAULT 'member' CHECK (found_from IN ('member','payments','dictation')),
  joined_on            DATE,
  left_on              DATE,
  created_at           TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at           TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS staff_household_idx ON staff (household_id, status);
CREATE INDEX IF NOT EXISTS staff_keys_idx ON staff USING gin (merchant_keys);

CREATE TABLE IF NOT EXISTS staff_event (
  id             BIGSERIAL PRIMARY KEY,
  household_id   BIGINT NOT NULL REFERENCES household(id),
  staff_id       BIGINT NOT NULL REFERENCES staff(id),
  kind           TEXT NOT NULL CHECK (kind IN ('salary','advance','recovery','bonus','leave','deduction','other','unsorted')),
  amount_paise   BIGINT CHECK (amount_paise IS NULL OR amount_paise > 0),
  days           NUMERIC(4,1) CHECK (days IS NULL OR days > 0),
  period         DATE,                          -- first of the month a salary, recovery or leave counts for
  on_date        DATE NOT NULL,
  status         TEXT NOT NULL DEFAULT 'paid' CHECK (status IN ('paid','owed','awaiting','none')),
  proposal_id    BIGINT REFERENCES txn_proposal(id),
  dictation_id   BIGINT REFERENCES dictation(id),
  by_member_id   BIGINT REFERENCES member(id),
  source         TEXT NOT NULL CHECK (source IN ('member','dictation','payment','card')),
  note           TEXT CHECK (note IS NULL OR length(note) <= 300),
  created_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS staff_event_staff_idx ON staff_event (staff_id, on_date);
CREATE UNIQUE INDEX IF NOT EXISTS staff_event_proposal_idx ON staff_event (proposal_id) WHERE proposal_id IS NOT NULL;

ALTER TABLE staff ENABLE ROW LEVEL SECURITY;
CREATE POLICY staff_household ON staff FOR SELECT USING (household_id = app_household());
GRANT SELECT ON staff TO money_app;
ALTER TABLE staff_event ENABLE ROW LEVEL SECURITY;
CREATE POLICY staff_event_household ON staff_event FOR SELECT USING (household_id = app_household());
GRANT SELECT ON staff_event TO money_app;

-- Dictation reads staff pay and leave ("gave the cook 2000 advance", "maid on leave 2 days").
ALTER TABLE dictation DROP CONSTRAINT IF EXISTS dictation_intent_check;
ALTER TABLE dictation ADD CONSTRAINT dictation_intent_check
  CHECK (intent IN ('expense','split','float','context','reminder','question','unknown','staff'));

COMMIT;
