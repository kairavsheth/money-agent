-- Who owes whom, explained (Kairav 2026-12-15). Money moved between two members' accounts is a
-- loan or paying back ('owed'), or support that nobody pays back ('support'). Unanswered (NULL), a
-- transfer between members doesn't count yet; the breakdown lists it to be answered.
ALTER TABLE household_transfer ADD COLUMN counts TEXT CHECK (counts IN ('owed','support'));
ALTER TABLE household_transfer ADD COLUMN counts_by_member_id BIGINT REFERENCES member(id);
ALTER TABLE household_transfer ADD COLUMN counts_at TIMESTAMPTZ;

-- Entries a member said were not a transfer (a purchase paired with an unrelated credit of the same
-- amount). The pairing never offers them again unless a member files them as a transfer.
CREATE TABLE not_transfer (
  entry_id     BIGINT PRIMARY KEY REFERENCES journal_entry(id),
  household_id BIGINT NOT NULL REFERENCES household(id),
  member_id    BIGINT REFERENCES member(id),
  created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
ALTER TABLE not_transfer ENABLE ROW LEVEL SECURITY;
CREATE POLICY not_transfer_read ON not_transfer FOR SELECT
  USING (household_id = app_household() AND can_see_entry(entry_id));
GRANT SELECT ON not_transfer TO money_app;
