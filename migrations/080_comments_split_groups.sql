-- 080_comments_split_groups.sql: comments on transactions, which Splitwise group a split goes in,
-- and each member's Splitwise groups and friends for the split question.
--
--  * txn_comment: anyone who can see a transaction can comment on it and read its comments. A
--    comment is written against the posted entry or, before it is posted, the member's proposal;
--    reads gather both, so a comment made on a card is still there once the payment is filed.
--  * txn_proposal.split_group_id / split_group_name: the Splitwise group the member said a shared
--    payment goes in (split_with keeps the people).
--  * context.kind: weddings and renovations are budgets of their own, beside trips, events, clubs,
--    projects and anything else.
--  * splitwise_contact: the member's Splitwise groups and friends, refreshed from Splitwise a few
--    times a day, offered as one-tap answers to "Split with who?".
--  * splitwise_link.category_account_id: the category the member filed their share of a Splitwise
--    expense under (Sync books it to Expenses:Splitwise). A new version of the expense undoes the
--    move on the old entry and makes it again on the new one.

BEGIN;

CREATE TABLE IF NOT EXISTS txn_comment (
  id            BIGSERIAL PRIMARY KEY,
  household_id  BIGINT NOT NULL REFERENCES household(id),
  entry_id      BIGINT REFERENCES journal_entry(id),
  proposal_id   BIGINT REFERENCES txn_proposal(id),
  member_id     BIGINT NOT NULL REFERENCES member(id),
  body          TEXT NOT NULL CHECK (length(btrim(body)) BETWEEN 1 AND 1000),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  deleted_at    TIMESTAMPTZ,
  CHECK (entry_id IS NOT NULL OR proposal_id IS NOT NULL)
);
CREATE INDEX IF NOT EXISTS txn_comment_entry_idx ON txn_comment (entry_id) WHERE entry_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS txn_comment_proposal_idx ON txn_comment (proposal_id) WHERE proposal_id IS NOT NULL;
ALTER TABLE txn_comment ENABLE ROW LEVEL SECURITY;
-- Visible with the transaction: its entry is visible to the member, or the proposal is theirs.
CREATE POLICY txn_comment_visible ON txn_comment FOR SELECT USING (household_id = app_household() AND (
  (entry_id IS NOT NULL AND can_see_entry(entry_id))
  OR (proposal_id IS NOT NULL AND EXISTS (SELECT 1 FROM txn_proposal p WHERE p.id = proposal_id))));
GRANT SELECT ON txn_comment TO money_app;

ALTER TABLE txn_proposal
  ADD COLUMN IF NOT EXISTS split_group_id   BIGINT,
  ADD COLUMN IF NOT EXISTS split_group_name TEXT CHECK (split_group_name IS NULL OR length(split_group_name) <= 100);

ALTER TABLE splitwise_link
  ADD COLUMN IF NOT EXISTS category_account_id BIGINT REFERENCES account(id);

CREATE TABLE IF NOT EXISTS splitwise_contact (
  member_id     BIGINT NOT NULL REFERENCES member(id),
  household_id  BIGINT NOT NULL REFERENCES household(id),
  kind          TEXT NOT NULL CHECK (kind IN ('group','friend')),
  splitwise_id  BIGINT NOT NULL,
  name          TEXT NOT NULL,
  people        TEXT[] NOT NULL DEFAULT '{}',   -- a group's other members, first names
  last_active   TIMESTAMPTZ,                    -- Splitwise's updated_at, to put recent ones first
  updated_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (member_id, kind, splitwise_id)
);
ALTER TABLE splitwise_contact ENABLE ROW LEVEL SECURITY;
CREATE POLICY splitwise_contact_own ON splitwise_contact USING (household_id = app_household() AND member_id = app_member());
GRANT SELECT ON splitwise_contact TO money_app;

ALTER TABLE context DROP CONSTRAINT IF EXISTS context_kind_check;
ALTER TABLE context ADD CONSTRAINT context_kind_check
  CHECK (kind IN ('trip','event','wedding','project','renovation','club','other'));

COMMIT;
