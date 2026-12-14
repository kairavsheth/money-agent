-- 330_member_relations.sql: who household members are to each other (Kairav, 2026-12-14).
--
-- "Dad spent it" has to mean Nitin when Kairav says it, and Kairav's grandfather when Kairav's son
-- says it, so a relation is stored from the speaker's side: member_relation (member_id, other_member_id,
-- relation) reads "other is member's <relation>". Setting one also writes the other side when it can be
-- worked out ("Nitin is my dad" makes Kairav Nitin's son, or child while Kairav's gender is unknown),
-- marked set_by = 'derived'; a member's own answer always wins over a derived row and is never
-- overwritten by one. `called` is what the speaker calls them when it isn't a plain relation word
-- ("Bade Papa"). member.nicknames are names the whole family uses for a member ("Nitinbhai").
--
-- Relations are family facts, not money: everyone in the household reads them. Writes go through the
-- backend (package kin) as the system; a member sets their own side, the admin may set anyone's.

BEGIN;

ALTER TABLE member ADD COLUMN IF NOT EXISTS nicknames TEXT[] NOT NULL DEFAULT '{}';

CREATE TABLE IF NOT EXISTS member_relation (
  household_id     BIGINT NOT NULL REFERENCES household(id),
  member_id        BIGINT NOT NULL,     -- the speaker
  other_member_id  BIGINT NOT NULL,     -- whom they mean
  relation         TEXT NOT NULL CHECK (relation IN (
    'dad','mom','parent','son','daughter','child','brother','sister','sibling','husband','wife','spouse',
    'grandpa','grandma','grandparent','grandson','granddaughter','grandchild','uncle','aunt','nephew','niece',
    'cousin','father_in_law','mother_in_law','son_in_law','daughter_in_law','brother_in_law','sister_in_law',
    'friend','other')),
  called           TEXT CHECK (called IS NULL OR length(called) BETWEEN 1 AND 40),
  set_by           TEXT NOT NULL CHECK (set_by IN ('member','admin','derived')),
  updated_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
  PRIMARY KEY (member_id, other_member_id),
  FOREIGN KEY (household_id, member_id) REFERENCES member(household_id, id),
  FOREIGN KEY (household_id, other_member_id) REFERENCES member(household_id, id),
  CHECK (member_id <> other_member_id)
);
CREATE INDEX IF NOT EXISTS member_relation_household_idx ON member_relation (household_id);

-- An invite may say who the new member is to the person inviting them ("my dad"); applied when the
-- code is redeemed.
ALTER TABLE invite ADD COLUMN IF NOT EXISTS relation TEXT;

ALTER TABLE member_relation ENABLE ROW LEVEL SECURITY;
DROP POLICY IF EXISTS member_relation_household ON member_relation;
CREATE POLICY member_relation_household ON member_relation FOR SELECT USING (household_id = app_household());
GRANT SELECT ON member_relation TO money_app;

COMMIT;
