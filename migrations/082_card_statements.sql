-- 082_card_statements.sql: C4 card statements read from the alerts themselves (backend/cardstmt).
-- A bank's "statement generated" / "payment due" SMS or email states the card's total due, minimum due
-- and due date without a PDF: each one read is kept here, and the obligations pass opens the card bill
-- from it exactly as from an imported statement (statement_import, migration 007).

BEGIN;

CREATE TABLE card_statement (
  id                 BIGSERIAL PRIMARY KEY,
  household_id       BIGINT NOT NULL REFERENCES household(id),
  member_id          BIGINT REFERENCES member(id),             -- whose phone or mailbox it reached
  registry_id        BIGINT REFERENCES account_registry(id),   -- null: no card on file with these digits yet
  institution        TEXT NOT NULL DEFAULT '',
  last4              TEXT CHECK (last4 ~ '^[0-9]{4}$'),
  statement_date     DATE,
  due_date           DATE,
  total_due_paise    BIGINT CHECK (total_due_paise >= 0),
  minimum_due_paise  BIGINT CHECK (minimum_due_paise >= 0),
  source             TEXT NOT NULL CHECK (source IN ('sms','notification','email')),
  raw_event_id       BIGINT NOT NULL UNIQUE REFERENCES raw_event(id),
  created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX card_statement_card_idx ON card_statement (household_id, last4, due_date);

ALTER TABLE card_statement ENABLE ROW LEVEL SECURITY;
CREATE POLICY card_statement_visible ON card_statement FOR SELECT USING (household_id = app_household() AND (
  member_id = app_member() OR (registry_id IS NOT NULL AND can_see_registry(registry_id))));
GRANT SELECT ON card_statement TO money_app;

-- How far the card-notice reader has read each household's raw events (system only).
CREATE TABLE card_notice_cursor (
  household_id       BIGINT PRIMARY KEY REFERENCES household(id),
  last_raw_event_id  BIGINT NOT NULL DEFAULT 0,
  updated_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE card_notice_cursor ENABLE ROW LEVEL SECURITY;

COMMIT;
