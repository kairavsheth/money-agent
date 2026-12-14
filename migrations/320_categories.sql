-- 320_categories.sql: one family-wide category list the household manages (Kairav, 2026-12-14).
--
-- Categories are the household's expense and income accounts (household-level, owner NULL), plus
-- Assets:Investing:* for money put into investments (it stays the family's money, so it is not an
-- expense). Every member's picker, card chips, System 1, the agent and the reports read the same
-- accounts, so a change here applies to the whole family.
--
--  * Hide: account.closed_on is set. A hidden category leaves every picker and is never guessed,
--    but payments already filed under it keep it. Unhide clears it.
--  * Rename (or move under another parent): the account row is renamed in place (postings point at
--    the id, so every filed payment follows), its sub-categories with it. category_alias keeps the
--    old name, so code or a reply that still says the old name lands on the renamed account
--    (ledger.EnsureAccount, ledger.Resolve), and so the merged-away name is never re-created.
--  * Merge: every payment's money moves to the other category by a move entry dated on its own day
--    with its own raw event (so it folds into its History row, like any re-filing); the proposals,
--    merchant memory, budgets and Splitwise links that named it point at the other category; the
--    merged account is closed with merged_into_id set and its name becomes an alias too.
--  * household.categories_version: the standard list grows over time (Investments, Pocket money,
--    ...); a household below the current version gets the missing ones once, without re-adding
--    any it renamed, merged or hid.

BEGIN;

ALTER TABLE account ADD COLUMN IF NOT EXISTS merged_into_id BIGINT REFERENCES account(id);

CREATE TABLE IF NOT EXISTS category_alias (
  household_id  BIGINT NOT NULL REFERENCES household(id),
  old_name      TEXT NOT NULL,
  account_id    BIGINT NOT NULL REFERENCES account(id),
  member_id     BIGINT REFERENCES member(id),
  created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (household_id, old_name)
);
ALTER TABLE category_alias ENABLE ROW LEVEL SECURITY;
CREATE POLICY category_alias_household ON category_alias FOR SELECT USING (household_id = app_household());
GRANT SELECT ON category_alias TO money_app;

ALTER TABLE household ADD COLUMN IF NOT EXISTS categories_version INT NOT NULL DEFAULT 0;

COMMIT;
