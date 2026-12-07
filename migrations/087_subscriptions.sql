-- 087_subscriptions.sql: subscription creep and autopay mandates (package C2).
--
--  * subscription_info: what the household knows about a subscription obligation beyond its next
--    charge: a free trial that turns paid on a day, a price change the service announced, who it is
--    shared with (each charge is then split that way without asking), and what the member said
--    when asked if they still use it ("using" or "cancel"; a charge after "cancel" is flagged).
--  * mandate: every autopay the household's messages and statements show (UPI AutoPay, e-mandate /
--    NACH, standing instruction, card): the payee, the account it debits, the amount (or limit), the
--    last charge, and whether it is still active. Found from sources only; nobody types them in.
--
-- Both are context, never money: nothing here moves a ledger entry. Visible like the obligation.

BEGIN;

CREATE TABLE IF NOT EXISTS subscription_info (
  obligation_id     BIGINT PRIMARY KEY REFERENCES obligation(id),
  household_id      BIGINT NOT NULL REFERENCES household(id),
  trial_ends_on     DATE,
  new_price_paise   BIGINT CHECK (new_price_paise IS NULL OR new_price_paise > 0),
  new_price_from    DATE,
  split_with        TEXT[] CHECK (split_with IS NULL OR cardinality(split_with) <= 10),
  split_group_id    BIGINT,
  split_group_name  TEXT CHECK (split_group_name IS NULL OR length(split_group_name) <= 100),
  verdict           TEXT CHECK (verdict IN ('using','cancel')),
  verdict_at        TIMESTAMPTZ,
  asked_at          TIMESTAMPTZ,
  updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE subscription_info ENABLE ROW LEVEL SECURITY;
CREATE POLICY subscription_info_visible ON subscription_info FOR SELECT USING (household_id = app_household()
  AND EXISTS (SELECT 1 FROM obligation o WHERE o.id = obligation_id));
GRANT SELECT ON subscription_info TO money_app;

CREATE TABLE IF NOT EXISTS mandate (
  id                   BIGSERIAL PRIMARY KEY,
  household_id         BIGINT NOT NULL REFERENCES household(id),
  member_id            BIGINT REFERENCES member(id),
  registry_id          BIGINT REFERENCES account_registry(id),
  payee                TEXT NOT NULL DEFAULT '',
  merchant_key         TEXT,
  kind                 TEXT NOT NULL CHECK (kind IN ('upi_autopay','emandate','standing_instruction','card','autopay')),
  amount_paise         BIGINT CHECK (amount_paise IS NULL OR amount_paise > 0),
  recurrence           TEXT,
  status               TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active','paused','revoked')),
  first_seen_on        DATE NOT NULL,
  last_seen_on         DATE NOT NULL,
  last_charged_on      DATE,
  charges              INT NOT NULL DEFAULT 0,
  obligation_id        BIGINT REFERENCES obligation(id),
  source_raw_event_id  BIGINT REFERENCES raw_event(id),
  dedupe_key           TEXT NOT NULL,
  UNIQUE (household_id, dedupe_key)
);
ALTER TABLE mandate ENABLE ROW LEVEL SECURITY;
CREATE POLICY mandate_visible ON mandate FOR SELECT USING (household_id = app_household()
  AND (member_id IS NULL OR member_id = app_member()));
GRANT SELECT ON mandate TO money_app;

-- Ledger debits already counted on a mandate (so the ledger pass is idempotent). System only.
CREATE TABLE IF NOT EXISTS mandate_entry_seen (
  entry_id      BIGINT PRIMARY KEY REFERENCES journal_entry(id),
  household_id  BIGINT NOT NULL REFERENCES household(id)
);
ALTER TABLE mandate_entry_seen ENABLE ROW LEVEL SECURITY;

COMMIT;
